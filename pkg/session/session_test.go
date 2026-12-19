package sessionutils

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"
)

const testCookie = "session_id"

// memStore is an in-memory Store; Expire records the TTL instead of expiring.
// fail makes the named operation fail on the given ID; after runs after every
// change of a key.
type memStore struct {
	mu    sync.Mutex
	data  map[string]map[string]string
	ttl   map[string]time.Duration
	fail  map[string]string // operation -> session ID
	after func(id string, fields map[string]string)

	beforeHSet func(id string) // runs under the lock before an HSet
}

func newMemStore() *memStore {
	return &memStore{data: map[string]map[string]string{}, ttl: map[string]time.Duration{}, fail: map[string]string{}}
}

var errInjected = errors.New("redis down")

func (m *memStore) failing(op, id string) bool {
	return m.fail[op] != "" && m.fail[op] == id
}

func (m *memStore) changed(id string) {
	if m.after != nil {
		cp := map[string]string{}
		for k, v := range m.data[id] {
			cp[k] = v
		}
		m.after(id, cp)
	}
}

func (m *memStore) Save(_ context.Context, id, key string, value any) error {
	return m.HSet(context.Background(), id, map[string]string{key: value.(string)})
}

func (m *memStore) Load(_ context.Context, id, key string) ([]byte, error) {
	v, err := m.HGet(context.Background(), id, key)
	return []byte(v), err
}

func (m *memStore) LoadJSON(context.Context, string, string, any) error {
	return errors.New("not implemented")
}

func (m *memStore) Delete(_ context.Context, id, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failing("Delete", id) {
		return errInjected
	}
	delete(m.data[id], key)
	if len(m.data[id]) == 0 {
		delete(m.data, id)
	}
	m.changed(id)
	return nil
}

func (m *memStore) Clear(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failing("Clear", id) {
		return errInjected
	}
	delete(m.data, id)
	delete(m.ttl, id)
	m.changed(id)
	return nil
}

func (m *memStore) HSet(_ context.Context, id string, values map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failing("HSet", id) {
		return errInjected
	}
	if m.beforeHSet != nil {
		m.beforeHSet(id)
	}
	if m.data[id] == nil {
		m.data[id] = map[string]string{}
	}
	for k, v := range values {
		m.data[id][k] = v
	}
	m.changed(id)
	return nil
}

func (m *memStore) HGetAll(_ context.Context, id string) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for k, v := range m.data[id] {
		out[k] = v
	}
	return out, nil
}

func (m *memStore) HGet(_ context.Context, id, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[id][key]
	if !ok {
		return "", errors.New("not found")
	}
	return v, nil
}

func (m *memStore) Expire(_ context.Context, id string, d time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failing("Expire", id) || (d == replacedGrace && m.failing("ExpireGrace", id)) {
		return errInjected
	}
	if _, ok := m.data[id]; ok {
		m.ttl[id] = d
	}
	return nil
}

func (m *memStore) exists(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.data[id]
	return ok
}

func (m *memStore) get(id, key string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[id][key]
}

func (m *memStore) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.data)
}

// newApp builds an app with the middleware; GET /id echoes the session ID,
// GET /user the session's user, POST /login regenerates the ID and saves a
// user, as a login handler does.
func newApp(t *testing.T, store *memStore) *fiber.App {
	t.Helper()
	app := fiber.New()
	app.Use(NewSessionMiddleware(SessionMiddlewareConfig{
		Store:           store,
		CookieName:      testCookie,
		Secure:          true,
		SessionDuration: time.Hour,
	}))
	app.Get("/id", func(c *fiber.Ctx) error {
		return c.SendString(MustGetSessionID(c))
	})
	app.Get("/user", func(c *fiber.Ctx) error {
		return c.SendString(store.get(MustGetSessionID(c), "user"))
	})
	app.Post("/login", func(c *fiber.Ctx) error {
		if _, err := RegenerateSessionID(c); err != nil {
			return c.Status(http.StatusInternalServerError).SendString(err.Error())
		}
		id := MustGetSessionID(c)
		if err := store.HSet(c.UserContext(), id, map[string]string{"user": "jane.doe@example.com"}); err != nil {
			return err
		}
		return c.SendString(id)
	})
	return app
}

type result struct {
	status int
	body   string
	cookie *http.Cookie // the session cookie the response set, or nil
}

func do(t *testing.T, app *fiber.App, method, path, cookie string) result {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: testCookie, Value: cookie})
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	r := result{status: resp.StatusCode, body: string(b)}
	for _, c := range resp.Cookies() {
		if c.Name == testCookie {
			r.cookie = c
		}
	}
	return r
}

// seed stores a session as the middleware would
func seed(store *memStore, id string, extra map[string]string) {
	v := map[string]string{"created_at": strconv.FormatInt(time.Now().Unix(), 10)}
	for k, x := range extra {
		v[k] = x
	}
	_ = store.HSet(context.Background(), id, v)
}

func mustID(t *testing.T) string {
	t.Helper()
	id, err := generateSessionID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestNewSessionWithoutCookie(t *testing.T) {
	store := newMemStore()
	r := do(t, newApp(t, store), http.MethodGet, "/id", "")

	if r.cookie == nil {
		t.Fatal("no session cookie set")
	}
	if r.cookie.Value != r.body || !validSessionID(r.body) {
		t.Fatalf("cookie %q, locals %q", r.cookie.Value, r.body)
	}
	if !r.cookie.HttpOnly || !r.cookie.Secure || r.cookie.SameSite != http.SameSiteLaxMode || r.cookie.Path != "/" {
		t.Errorf("cookie attributes: %+v", r.cookie)
	}
	if store.get(r.body, "created_at") == "" {
		t.Error("created_at not stored")
	}
	if store.ttl[r.body] != time.Hour {
		t.Errorf("new session TTL %v, want 1h", store.ttl[r.body])
	}
}

// A client must not be able to choose its own session ID (session fixation)
func TestRejectsIDsTheServerDidNotIssue(t *testing.T) {
	cases := map[string]string{
		"short":            "attacker",
		"non-hex":          strings.Repeat("z", 64),
		"uppercase hex":    strings.Repeat("A", 64),
		"too long":         strings.Repeat("a", 65),
		"well-formed, new": strings.Repeat("ab", 32),
	}
	for name, forged := range cases {
		t.Run(name, func(t *testing.T) {
			store := newMemStore()
			r := do(t, newApp(t, store), http.MethodGet, "/id", forged)

			if r.body == forged {
				t.Fatal("forged session ID accepted")
			}
			if r.cookie == nil || r.cookie.Value != r.body {
				t.Fatal("no fresh session cookie set")
			}
			if store.exists(forged) {
				t.Error("a session was created under the forged ID")
			}
		})
	}
}

func TestKnownSessionKept(t *testing.T) {
	store := newMemStore()
	id := mustID(t)
	seed(store, id, nil)

	r := do(t, newApp(t, store), http.MethodGet, "/id", id)

	if r.body != id {
		t.Fatalf("session ID changed to %q", r.body)
	}
	if r.cookie != nil {
		t.Error("cookie re-set for an existing session")
	}
	if store.ttl[id] != time.Hour {
		t.Errorf("TTL not refreshed: %v", store.ttl[id])
	}
}

// The cookie's Expires is set when it's sent and doesn't slide with the
// TTL: an active session gets it again once a quarter of its lifetime passed
// (review finding: logged out SessionDuration after the login)
func TestCookieRenewedForActiveSession(t *testing.T) {
	store := newMemStore()
	app := newApp(t, store)
	id := mustID(t)
	old := strconv.FormatInt(time.Now().Add(-16*time.Minute).Unix(), 10) // > 1h/4
	_ = store.HSet(context.Background(), id, map[string]string{"created_at": old, "renewed_at": old})

	r := do(t, app, http.MethodGet, "/id", id)
	if r.body != id {
		t.Fatalf("session ID changed to %q", r.body)
	}
	if r.cookie == nil || r.cookie.Value != id {
		t.Fatal("cookie not renewed")
	}
	if !r.cookie.Expires.After(time.Now().Add(59 * time.Minute)) {
		t.Errorf("renewed cookie expires %v", r.cookie.Expires)
	}
	if store.get(id, "renewed_at") == "" {
		t.Error("renewed_at not stored")
	}

	// Renewed just now: not again on the next request
	if r := do(t, app, http.MethodGet, "/id", id); r.cookie != nil {
		t.Error("cookie re-sent right after a renewal")
	}
}

// A renewal due on a request whose handler runs while another request
// replaces the session (a login, a TOTP step), or which logs in itself,
// doesn't send the old cookie: it would come after the login cookie
// (review finding)
func TestRenewalRacingLoginInsideHandler(t *testing.T) {
	for name, inHandler := range map[string]func(c *fiber.Ctx, s *memStore, id string){
		"another request logs in": func(_ *fiber.Ctx, s *memStore, id string) {
			s.mu.Lock()
			s.data[id] = map[string]string{"valid_till": strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)}
			s.mu.Unlock()
		},
		"this request logs in": func(c *fiber.Ctx, _ *memStore, _ string) {
			if _, err := RegenerateSessionID(c); err != nil {
				panic(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := newMemStore()
			id := mustID(t)
			old := strconv.FormatInt(time.Now().Add(-50*time.Minute).Unix(), 10)
			_ = store.HSet(context.Background(), id, map[string]string{"created_at": old, "renewed_at": old})

			app := fiber.New()
			app.Use(NewSessionMiddleware(SessionMiddlewareConfig{Store: store, CookieName: testCookie, SessionDuration: time.Hour}))
			app.Get("/slow", func(c *fiber.Ctx) error {
				inHandler(c, store, id)
				return c.SendString(MustGetSessionID(c))
			})

			r := do(t, app, http.MethodGet, "/slow", id)
			if r.cookie != nil && r.cookie.Value == id {
				t.Fatal("old cookie sent after the session was replaced")
			}
		})
	}
}

// A pre-login session's cookie is never renewed: the renewal could race the
// login that replaces it and overwrite the login cookie (review finding)
func TestPreLoginCookieNotRenewed(t *testing.T) {
	store := newMemStore()
	id := mustID(t)
	old := strconv.FormatInt(time.Now().Add(-50*time.Minute).Unix(), 10)
	_ = store.HSet(context.Background(), id, map[string]string{"created_at": old})

	if r := do(t, newApp(t, store), http.MethodGet, "/id", id); r.cookie != nil {
		t.Fatal("pre-login cookie renewed")
	}
}

// A renewal that finds the session replaced (a login meanwhile) doesn't send
// the old cookie; one racing a logout leaves no key without a TTL
func TestRenewalRacingLoginOrLogout(t *testing.T) {
	for name, race := range map[string]func(s *memStore, id string){
		"login": func(s *memStore, id string) {
			s.data[id] = map[string]string{"valid_till": strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)}
		},
		"logout": func(s *memStore, id string) { delete(s.data, id); delete(s.ttl, id) },
	} {
		t.Run(name, func(t *testing.T) {
			store := newMemStore()
			id := mustID(t)
			old := strconv.FormatInt(time.Now().Add(-50*time.Minute).Unix(), 10)
			_ = store.HSet(context.Background(), id, map[string]string{"created_at": old, "renewed_at": old})

			// the race lands between the middleware's read and its renewal write
			raced := false
			store.beforeHSet = func(hid string) {
				if hid == id && !raced {
					raced = true
					race(store, id)
				}
			}

			r := do(t, newApp(t, store), http.MethodGet, "/id", id)
			if r.cookie != nil {
				t.Errorf("old cookie %q re-sent", r.cookie.Value)
			}
			if store.exists(id) && store.ttl[id] == 0 {
				t.Error("key left without a TTL")
			}
		})
	}
}

// A key without created_at (a write after expiry, a dead marker) is not a
// session; it's removed, as it may have no TTL
func TestLeftoverKeyCleared(t *testing.T) {
	store := newMemStore()
	id := mustID(t)
	_ = store.HSet(context.Background(), id, map[string]string{"user": "jane.doe@example.com"})

	r := do(t, newApp(t, store), http.MethodGet, "/user", id)
	if r.body != "" {
		t.Fatalf("leftover key served as a session of %q", r.body)
	}
	if store.exists(id) {
		t.Error("leftover key kept")
	}
	if r.cookie == nil {
		t.Error("no fresh session cookie")
	}
}

// The fixation scenario end to end: an ID the attacker holds before the
// victim logs in is worthless afterwards.
func TestLoginRegeneratesSessionID(t *testing.T) {
	store := newMemStore()
	app := newApp(t, store)

	// The attacker gets a valid, server-issued pre-login session...
	planted := do(t, app, http.MethodGet, "/id", "").body

	// ...plants it in the victim's browser; the victim logs in with it
	login := do(t, app, http.MethodPost, "/login", planted)

	if login.body == planted {
		t.Fatal("session ID not regenerated on login")
	}
	if login.cookie == nil || login.cookie.Value != login.body {
		t.Fatal("login response doesn't set the new session cookie")
	}
	if store.get(planted, "created_at") != "" {
		t.Fatal("pre-login ID still a session")
	}
	if store.ttl[planted] != replacedGrace {
		t.Errorf("marker TTL %v, want %v", store.ttl[planted], replacedGrace)
	}
	if store.get(login.body, "user") != "jane.doe@example.com" {
		t.Error("user not saved under the new ID")
	}

	// The attacker's ID gives an empty throwaway session, not the
	// victim's, and doesn't reveal the new ID
	r := do(t, app, http.MethodGet, "/user", planted)
	if r.body != "" {
		t.Fatalf("planted ID served the session of %q", r.body)
	}
	if r.cookie != nil {
		t.Errorf("Set-Cookie %q through the replaced ID", r.cookie.Value)
	}
	if id := do(t, app, http.MethodGet, "/id", planted).body; id == planted || id == login.body {
		t.Fatalf("replaced ID served as %q", id)
	}

	// After the grace the planted ID is unknown: a fresh session, and the
	// dead marker is removed
	store.mu.Lock()
	store.data[planted][fieldValidTill] = strconv.FormatInt(time.Now().Add(-time.Second).Unix(), 10)
	store.mu.Unlock()
	r = do(t, app, http.MethodGet, "/id", planted)
	if r.body == planted || r.body == login.body || r.cookie == nil {
		t.Fatalf("planted ID after grace: %q", r.body)
	}
	if store.exists(planted) {
		t.Error("dead marker kept")
	}
}

// A request in flight with the pre-login cookie, handled after the login,
// must not overwrite the new cookie (logged out right after logging in)
func TestRequestAfterLoginKeepsNewCookie(t *testing.T) {
	store := newMemStore()
	app := newApp(t, store)

	pre := do(t, app, http.MethodGet, "/id", "").body
	do(t, app, http.MethodPost, "/login", pre)

	late := do(t, app, http.MethodGet, "/user", pre)
	if late.cookie != nil {
		t.Fatalf("late request set cookie %q over the login cookie", late.cookie.Value)
	}
	if late.body != "" {
		t.Error("late request with the pre-login ID is authenticated")
	}
}

// A handler that passed the middleware before the login may still write into
// the old key: the marker's contents are never served
func TestMarkerContentsIgnored(t *testing.T) {
	store := newMemStore()
	app := newApp(t, store)

	pre := do(t, app, http.MethodGet, "/id", "").body
	do(t, app, http.MethodPost, "/login", pre)
	_ = store.HSet(context.Background(), pre, map[string]string{"user": "jane.doe@example.com"})

	if r := do(t, app, http.MethodGet, "/user", pre); r.body != "" {
		t.Fatalf("written-into marker served as a session of %q", r.body)
	}
}

// The throwaway session a replaced ID gets is a real key that expires with
// the marker: a handler writing into it leaves no key without a TTL
func TestThrowawaySessionExpires(t *testing.T) {
	store := newMemStore()
	app := newApp(t, store)

	pre := do(t, app, http.MethodGet, "/id", "").body
	do(t, app, http.MethodPost, "/login", pre)

	throwaway := do(t, app, http.MethodGet, "/id", pre).body
	if !store.exists(throwaway) {
		t.Fatal("throwaway session not stored")
	}
	if store.ttl[throwaway] != replacedGrace {
		t.Errorf("throwaway TTL %v, want %v", store.ttl[throwaway], replacedGrace)
	}
}

// During the replacement the old key is a session or a marker at every
// moment, never missing: else a request with the old cookie would get a
// fresh session and a Set-Cookie over the login cookie
func TestReplacementNeverLeavesTheKeyMissing(t *testing.T) {
	store := newMemStore()
	app := newApp(t, store)
	pre := mustID(t)
	seed(store, pre, map[string]string{"pending": "x", "theme": "dark"})

	var states []map[string]string
	store.after = func(id string, fields map[string]string) {
		if id == pre {
			states = append(states, fields)
		}
	}
	if r := do(t, app, http.MethodPost, "/login", pre); r.status != http.StatusOK {
		t.Fatalf("login: %d %s", r.status, r.body)
	}

	if len(states) == 0 {
		t.Fatal("old key not touched")
	}
	for i, st := range states {
		if st[fieldCreatedAt] == "" && st[fieldValidTill] == "" {
			t.Fatalf("step %d: old key neither a session nor a marker: %v", i, st)
		}
	}
	if last := states[len(states)-1]; len(last) != 1 || last[fieldValidTill] == "" {
		t.Errorf("old key ends as %v, want only the marker", last)
	}
}

// If the old session can't be turned into a marker the login fails, the old
// key is deleted and the new session removed: the old ID must not stay a
// full session while the login reports success
func TestRegenerateFailsClosed(t *testing.T) {
	for _, op := range []string{"HSet", "ExpireGrace", "Delete"} {
		t.Run(op, func(t *testing.T) {
			store := newMemStore()
			app := newApp(t, store)
			pre := mustID(t)
			seed(store, pre, map[string]string{"pending": "x"})
			store.fail[op] = pre

			r := do(t, app, http.MethodPost, "/login", pre)
			if r.status == http.StatusOK {
				t.Fatal("login succeeded")
			}
			if r.cookie != nil {
				t.Error("new cookie set on a failed login")
			}
			if store.exists(pre) {
				t.Error("old key not deleted")
			}
			if store.count() != 0 {
				t.Errorf("new session left behind: %d keys", store.count())
			}
		})
	}
}

func TestRegenerateErrorWhenOldCannotBeDeleted(t *testing.T) {
	store := newMemStore()
	app := newApp(t, store)
	pre := mustID(t)
	seed(store, pre, nil)
	store.fail["Delete"] = pre
	store.fail["Clear"] = pre

	if r := do(t, app, http.MethodPost, "/login", pre); r.status == http.StatusOK || !strings.Contains(r.body, "redis down") {
		t.Fatalf("login: %d %q", r.status, r.body)
	}
}

func TestRegenerateCopiesPreLoginData(t *testing.T) {
	store := newMemStore()
	app := newApp(t, store)
	id := mustID(t)
	seed(store, id, map[string]string{"oauth_state": "xyz"})

	newID := do(t, app, http.MethodPost, "/login", id).body
	if store.get(newID, "oauth_state") != "xyz" {
		t.Error("pre-login data not carried over")
	}
	if store.get(id, "oauth_state") != "" {
		t.Error("pre-login data left under the old ID")
	}
	if store.ttl[newID] != time.Hour {
		t.Errorf("new session TTL %v", store.ttl[newID])
	}
}

func TestRegenerateWithoutMiddleware(t *testing.T) {
	app := fiber.New()
	var got error
	app.Get("/", func(c *fiber.Ctx) error {
		_, got = RegenerateSessionID(c)
		return nil
	})
	if _, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil)); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(got, ErrNoSessionMiddleware) {
		t.Fatalf("got %v, want ErrNoSessionMiddleware", got)
	}
}

func TestSameSiteConfigured(t *testing.T) {
	app := fiber.New()
	app.Use(NewSessionMiddleware(SessionMiddlewareConfig{
		Store: newMemStore(), CookieName: testCookie, Secure: true, SameSite: "None", SessionDuration: time.Hour,
	}))
	app.Get("/id", func(c *fiber.Ctx) error { return c.SendString(MustGetSessionID(c)) })

	r := do(t, app, http.MethodGet, "/id", "")
	if r.cookie == nil || r.cookie.SameSite != http.SameSiteNoneMode {
		t.Fatalf("SameSite not None: %+v", r.cookie)
	}
}

func TestValidSessionID(t *testing.T) {
	if !validSessionID(mustID(t)) {
		t.Error("generated ID rejected")
	}
	for _, bad := range []string{"", "abc", strings.Repeat("g", 64), strings.Repeat("a", 63) + "-"} {
		if validSessionID(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Concurrent requests: the middleware must not race on its config
func TestConcurrentRequests(t *testing.T) {
	app := newApp(t, newMemStore())
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/id", nil)); err == nil {
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
}
