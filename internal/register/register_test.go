package register

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadSecret(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ text, want, err string }{
		{"s3cret\n", "s3cret", ""},
		{"server_name: x\nregistration_shared_secret: \"a;b=c\"\n", "a;b=c", ""},
		{"server_name: x\n", "", "neither"},
		{"", "", "neither"},
	} {
		p := filepath.Join(dir, "secret")
		os.WriteFile(p, []byte(c.text), 0o600)
		got, warn, err := ReadSecret(p)
		if got != c.want || warn != "" || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%q: %q %q %v", c.text, got, warn, err)
		}
	}
	p := filepath.Join(dir, "open")
	os.WriteFile(p, []byte("s\n"), 0o644)
	if _, warn, _ := ReadSecret(p); !strings.Contains(warn, "chmod 600") {
		t.Errorf("no warning for a file others may read: %q", warn)
	}
}

// A stand-in for Synapse's registration: it checks the signature, refuses
// a name in use, and counts the sessions left open.
func TestAccountAgainstAStandIn(t *testing.T) {
	const secret = "the-secret"
	open := map[string]bool{}
	taken := map[string]bool{"taken": true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/_synapse/admin/v1/register":
			json.NewEncoder(w).Encode(map[string]string{"nonce": "n1"})
		case r.Method == http.MethodPost && r.URL.Path == "/_synapse/admin/v1/register":
			var b map[string]any
			json.NewDecoder(r.Body).Decode(&b)
			user, pw := b["username"].(string), b["password"].(string)
			if b["mac"] != mac(secret, "n1", user, pw) || b["admin"] != false {
				w.WriteHeader(403)
				json.NewEncoder(w).Encode(map[string]string{"errcode": "M_FORBIDDEN", "error": "HMAC incorrect"})
				return
			}
			if taken[user] {
				w.WriteHeader(400)
				json.NewEncoder(w).Encode(map[string]string{"errcode": "M_USER_IN_USE", "error": "User ID already taken."})
				return
			}
			open["tok-"+user] = true
			json.NewEncoder(w).Encode(map[string]string{"user_id": "@" + user + ":example.org", "access_token": "tok-" + user})
		case r.URL.Path == "/_matrix/client/v3/logout":
			delete(open, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			w.Write([]byte("{}"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	id, err := Account(ctx, srv.URL, secret, "agent.one", NewPassword())
	if err != nil || id != "@agent.one:example.org" || len(open) != 0 {
		t.Fatalf("%q %v, sessions left open %v", id, err, open)
	}
	if _, err := Account(ctx, srv.URL, secret, "taken", "pw"); !errors.Is(err, ErrInUse) {
		t.Fatalf("an account in use: %v", err)
	}
	if _, err := Account(ctx, srv.URL, "wrong", "agent.two", "pw"); err == nil || !strings.Contains(err.Error(), "HMAC") {
		t.Fatalf("a wrong secret: %v", err)
	}
}

// Against the test homeserver, when one is running (test/homeserver):
// the account is made, can log in with its password, and is left with no
// session from registering.
func TestAccountOnTheTestHomeserver(t *testing.T) {
	hs, dir := os.Getenv("TEST_HOMESERVER_URL"), os.Getenv("TEST_HOMESERVER_DIR")
	if hs == "" || dir == "" {
		t.Skip("no test homeserver: run test/homeserver/start.sh and export what it prints")
	}
	secret, _, err := ReadSecret(filepath.Join(dir, "homeserver.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	user, pw := "reg.test-"+strings.ToLower(NewPassword()[:6]), NewPassword()
	user = strings.NewReplacer("_", "x").Replace(user)
	id, err := Account(ctx, hs, secret, user, pw)
	if err != nil || id != "@"+user+":localhost" {
		t.Fatalf("%q %v", id, err)
	}
	if _, err := Account(ctx, hs, secret, user, pw); !errors.Is(err, ErrInUse) {
		t.Fatalf("again: %v", err)
	}
	client := &http.Client{}
	var login struct {
		AccessToken string `json:"access_token"`
	}
	if err := do(ctx, client, http.MethodPost, hs+"/_matrix/client/v3/login", "", map[string]any{
		"type": "m.login.password", "identifier": map[string]string{"type": "m.id.user", "user": user}, "password": pw,
	}, &login); err != nil {
		t.Fatalf("logging in: %v", err)
	}
	var devices struct {
		Devices []struct {
			ID string `json:"device_id"`
		} `json:"devices"`
	}
	if err := do(ctx, client, http.MethodGet, hs+"/_matrix/client/v3/devices", login.AccessToken, nil, &devices); err != nil {
		t.Fatal(err)
	}
	if len(devices.Devices) != 1 {
		t.Fatalf("devices %v: registering left a session open", devices.Devices)
	}
}
