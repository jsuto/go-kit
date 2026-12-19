package sessionutils

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v2"
)

// sessionIDBytes is the number of random bytes of a session ID; its hex form
// is twice as long.
const sessionIDBytes = 32

// localsSessionID and localsConfig are the fiber.Ctx Locals keys the
// middleware sets.
const (
	localsSessionID = "session_id"
	localsConfig    = "session_config"
)

// Session hash fields the middleware itself uses. A session has created_at;
// an ID replaced by RegenerateSessionID has valid_till, the marker.
const (
	fieldCreatedAt = "created_at"
	fieldValidTill = "valid_till" // unix time after which the marker is ignored
	fieldRenewedAt = "renewed_at" // unix time the cookie of a logged-in session was last sent
)

// replacedGrace is how long the ID RegenerateSessionID replaced keeps its
// marker. A request still in flight with the old cookie is then served as an
// empty session without a Set-Cookie, so it can't overwrite the new cookie in
// the browser (and log the user out right after the login).
const replacedGrace = time.Minute

// ErrNoSessionMiddleware is returned by RegenerateSessionID when the request
// didn't pass through the session middleware.
var ErrNoSessionMiddleware = errors.New("session middleware not configured for this request")

// SessionMiddlewareConfig defines the config for the session middleware
type SessionMiddlewareConfig struct {
	Store           Store
	CookieName      string
	Secure          bool
	SameSite        string // defaults to "Lax"; use "None" when Piler is embedded in a cross-origin iframe
	SessionDuration time.Duration
}

// NewSessionMiddleware returns a Fiber middleware that handles session ID
// creation and TTL refreshing.
//
// Only session IDs the server issued are accepted: a cookie that isn't a
// well-formed ID, or names no session in the store, is replaced by a fresh
// one, so a client can't choose its own session ID. Call RegenerateSessionID
// after a successful login as well, so an ID planted before the login
// doesn't become an authenticated one (session fixation, CWE-384).
func NewSessionMiddleware(config SessionMiddlewareConfig) fiber.Handler {
	if config.SameSite == "" {
		config.SameSite = "Lax"
	}

	cfg := &config

	return func(c *fiber.Ctx) error {
		ctx := context.Background()

		c.Locals(localsConfig, cfg)

		sessionID := c.Cookies(cfg.CookieName)

		var data map[string]string

		if validSessionID(sessionID) {
			var err error
			data, err = cfg.Store.HGetAll(ctx, sessionID)
			if err != nil {
				return fiber.ErrInternalServerError
			}
		}

		// An ID RegenerateSessionID replaced a moment ago: an empty session
		// under a throwaway ID, so nothing written into the old key since
		// is read, and no Set-Cookie. It's a real key that expires with the
		// marker, so a handler writing into it leaves nothing behind. A
		// marker past its deadline is dead even if its TTL was never set.
		if till := data[fieldValidTill]; till != "" {
			if markerAlive(till) {
				throwaway, err := createSession(ctx, cfg, replacedGrace)
				if err != nil {
					return fiber.ErrInternalServerError
				}
				c.Locals(localsSessionID, throwaway)
				return c.Next()
			}
			_ = cfg.Store.Clear(ctx, sessionID)
			data = nil
		}

		// Every session the middleware creates has created_at: anything
		// else is an ID the server didn't issue, or one that expired
		if data[fieldCreatedAt] == "" {
			// A leftover key without created_at (a dead marker, a write
			// after expiry): don't keep it, it may have no TTL
			if len(data) > 0 {
				_ = cfg.Store.Clear(ctx, sessionID)
			}

			newSessionID, err := newSession(ctx, c, cfg)
			if err != nil {
				return fiber.ErrInternalServerError
			}
			c.Locals(localsSessionID, newSessionID)
			return c.Next()
		}

		// The cookie's Expires doesn't slide with the TTL: the cookie of a
		// session RegenerateSessionID made (a login) is sent again once a
		// quarter of its lifetime passed, so an active user isn't logged
		// out SessionDuration after the login. Not for a pre-login session:
		// its renewal could race the login that replaces it and overwrite
		// the login cookie. Written before the TTL is refreshed, so the TTL
		// covers it even if the key was deleted meanwhile.
		renew := cookieDue(data, cfg.SessionDuration)
		if renew {
			if err := cfg.Store.HSet(ctx, sessionID, map[string]string{
				fieldRenewedAt: strconv.FormatInt(time.Now().Unix(), 10),
			}); err != nil {
				renew = false
			}
		}

		// Existing session, refresh TTL
		if err := cfg.Store.Expire(ctx, sessionID, cfg.SessionDuration); err != nil {
			return fiber.ErrInternalServerError
		}

		c.Locals(localsSessionID, sessionID)

		err := c.Next()

		// The renewed cookie goes out with the response, after the handler:
		// only if the handler didn't move the session (a login) and it's
		// still the session, not replaced or deleted by another request
		// meanwhile
		if renew {
			if current, _ := c.Locals(localsSessionID).(string); current == sessionID {
				if now, herr := cfg.Store.HGetAll(ctx, sessionID); herr == nil && now[fieldCreatedAt] != "" && now[fieldValidTill] == "" {
					setCookie(c, cfg, sessionID)
				}
			}
		}

		return err
	}
}

// RegenerateSessionID gives the request's session a new ID: it copies the
// session data to the new ID, sets the new cookie, turns the old ID into a
// marker (see replacedGrace) and updates the ID GetSessionID returns. The old
// ID never leads to the new session, so whoever planted it gets nothing. Call
// it on every successful authentication, before saving the user into the
// session. On an error the login must fail: the old session may still exist.
func RegenerateSessionID(c *fiber.Ctx) (string, error) {
	cfg, ok := c.Locals(localsConfig).(*SessionMiddlewareConfig)
	if !ok || cfg == nil {
		return "", ErrNoSessionMiddleware
	}

	oldSessionID, err := GetSessionID(c)
	if err != nil {
		return "", err
	}

	ctx := c.UserContext()

	oldData, err := cfg.Store.HGetAll(ctx, oldSessionID)
	if err != nil {
		return "", err
	}

	newSessionID, err := generateSessionID()
	if err != nil {
		return "", err
	}

	// Copy old data to new session, without a marker
	newData := make(map[string]string, len(oldData)+1)
	for k, v := range oldData {
		newData[k] = v
	}
	delete(newData, fieldValidTill)
	now := strconv.FormatInt(time.Now().Unix(), 10)
	newData[fieldCreatedAt] = now
	newData[fieldRenewedAt] = now // its cookie is sent below

	if err := cfg.Store.HSet(ctx, newSessionID, newData); err != nil {
		return "", err
	}

	if err := cfg.Store.Expire(ctx, newSessionID, cfg.SessionDuration); err != nil {
		_ = cfg.Store.Clear(ctx, newSessionID)
		return "", err
	}

	if err := replaceWithMarker(ctx, cfg, oldSessionID, oldData); err != nil {
		_ = cfg.Store.Clear(ctx, newSessionID)
		return "", err
	}

	setCookie(c, cfg, newSessionID)
	c.Locals(localsSessionID, newSessionID)

	return newSessionID, nil
}

// replaceWithMarker turns the old session into a marker: valid_till first,
// then its TTL, then its data fields go. In that order the key is a session
// or a marker at every moment, never missing (a request with the old cookie
// would get a fresh session and a Set-Cookie), and the middleware ignores
// what a marker holds. Fails closed: if the marker can't be completed, the
// key is deleted, and if even that fails, the error says so.
func replaceWithMarker(ctx context.Context, cfg *SessionMiddlewareConfig, sessionID string, data map[string]string) error {
	marker := map[string]string{
		fieldValidTill: strconv.FormatInt(time.Now().Add(replacedGrace).Unix(), 10),
	}

	err := cfg.Store.HSet(ctx, sessionID, marker)
	if err == nil {
		err = cfg.Store.Expire(ctx, sessionID, replacedGrace)
	}
	for key := range data {
		if err != nil {
			break
		}
		if key != fieldValidTill {
			err = cfg.Store.Delete(ctx, sessionID, key)
		}
	}

	if err != nil {
		return errors.Join(err, cfg.Store.Clear(ctx, sessionID))
	}

	return nil
}

// GetOrCreateSessionID checks if a session ID cookie exists, otherwise creates one.
//
// Deprecated: it accepts any cookie value as the session ID, so a client can
// pick its own. The session middleware no longer uses it.
func GetOrCreateSessionID(c *fiber.Ctx, cookieName string, secure bool, sameSite string, sessionDuration time.Duration) (sessionID string, isNew bool, err error) {
	cookie := c.Cookies(cookieName)
	if cookie != "" {
		return cookie, false, nil
	}

	// Generate new session ID
	sessionID, err = generateSessionID()
	if err != nil {
		return "", false, err
	}

	setCookie(c, &SessionMiddlewareConfig{CookieName: cookieName, Secure: secure, SameSite: sameSite, SessionDuration: sessionDuration}, sessionID)

	return sessionID, true, nil
}

// cookieDue reports whether the cookie of a session RegenerateSessionID made
// (it has renewed_at) was sent more than a quarter of its lifetime ago
func cookieDue(data map[string]string, lifetime time.Duration) bool {
	sent, err := strconv.ParseInt(data[fieldRenewedAt], 10, 64)
	return err == nil && time.Since(time.Unix(sent, 0)) > lifetime/4
}

// markerAlive reports whether the valid_till of a marker is in the future;
// a malformed one is dead.
func markerAlive(validTill string) bool {
	till, err := strconv.ParseInt(validTill, 10, 64)
	return err == nil && time.Now().Unix() <= till
}

// validSessionID reports whether id has the form generateSessionID gives:
// the lowercase hex of sessionIDBytes bytes.
func validSessionID(id string) bool {
	if len(id) != 2*sessionIDBytes {
		return false
	}
	for i := 0; i < len(id); i++ {
		ch := id[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

// generateSessionID creates a new random session ID
func generateSessionID() (string, error) {
	bytes := make([]byte, sessionIDBytes)
	_, err := rand.Read(bytes)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// newSession creates an empty session with a fresh ID and sets its cookie
func newSession(ctx context.Context, c *fiber.Ctx, config *SessionMiddlewareConfig) (string, error) {
	sessionID, err := createSession(ctx, config, config.SessionDuration)
	if err != nil {
		return "", err
	}

	setCookie(c, config, sessionID)

	return sessionID, nil
}

// createSession stores an empty session with a fresh ID that expires after ttl
func createSession(ctx context.Context, config *SessionMiddlewareConfig, ttl time.Duration) (string, error) {
	sessionID, err := generateSessionID()
	if err != nil {
		return "", err
	}

	if err := config.Store.HSet(ctx, sessionID, map[string]string{
		fieldCreatedAt: strconv.FormatInt(time.Now().Unix(), 10),
	}); err != nil {
		return "", err
	}

	if err := config.Store.Expire(ctx, sessionID, ttl); err != nil {
		_ = config.Store.Clear(ctx, sessionID)
		return "", err
	}

	return sessionID, nil
}

func setCookie(c *fiber.Ctx, config *SessionMiddlewareConfig, sessionID string) {
	c.Cookie(&fiber.Cookie{
		Name:     config.CookieName,
		Value:    sessionID,
		HTTPOnly: true,
		Secure:   config.Secure,
		SameSite: config.SameSite,
		Path:     "/",
		Expires:  time.Now().Add(config.SessionDuration),
	})
}

// GetSessionID safely extracts session ID from Fiber Locals
func GetSessionID(c *fiber.Ctx) (string, error) {
	val := c.Locals(localsSessionID)
	if val == nil {
		return "", fiber.ErrUnauthorized
	}
	sessionID, ok := val.(string)
	if !ok || sessionID == "" {
		return "", fiber.ErrUnauthorized
	}
	return sessionID, nil
}

// MustGetSessionID returns the session ID or panics if not found
func MustGetSessionID(c *fiber.Ctx) string {
	sessionID, err := GetSessionID(c)
	if err != nil {
		panic("missing session ID")
	}
	return sessionID
}
