// Package register makes an agent's Matrix account on a Synapse homeserver
// with the homeserver's registration secret, as Synapse's own
// register_new_matrix_user does: it asks the homeserver for a nonce, then
// sends the account signed with the secret. The secret is read from a file
// the owner names each time, and is never kept.
package register

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// ErrInUse means the account exists already.
var ErrInUse = errors.New("the account exists already")

// localpart is what Matrix allows before the colon of a user id.
var localpart = regexp.MustCompile(`^@([a-z0-9._=/+-]+):`)

// Localpart is the part of a Matrix id before the colon, without the @.
func Localpart(id string) (string, error) {
	m := localpart.FindStringSubmatch(id)
	if m == nil {
		return "", fmt.Errorf("%q is not a Matrix id such as @agent:example.org", id)
	}
	return m[1], nil
}

// ReadSecret reads the registration secret from a file holding only the
// secret, or from a Synapse configuration with a registration_shared_secret
// line. It warns when others than the file's owner may read it.
func ReadSecret(path string) (secret, warning string, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", "", err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		warning = fmt.Sprintf("%s may be read by others than its owner; make it yours alone with chmod 600", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "registration_shared_secret:"); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`), warning, nil
		}
	}
	secret = strings.TrimSpace(string(b))
	if secret == "" || strings.ContainsAny(secret, "\n:") {
		return "", "", fmt.Errorf("%s holds neither a secret alone nor a registration_shared_secret line", path)
	}
	return secret, warning, nil
}

// NewPassword is a password for a new account: 24 random bytes, written in
// 32 letters, digits, - and _.
func NewPassword() string {
	b := make([]byte, 24)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// mac signs a registration as Synapse checks it: HMAC-SHA1 with the secret
// over the nonce, the user, the password and "notadmin", separated by NULs.
func mac(secret, nonce, user, password string) string {
	h := hmac.New(sha1.New, []byte(secret))
	h.Write([]byte(nonce + "\x00" + user + "\x00" + password + "\x00" + "notadmin"))
	return hex.EncodeToString(h.Sum(nil))
}

// Account makes an account that is not an administrator, and returns its
// user id. The session that registering opens is closed again at once, so
// that the account's only device is the one its key holder makes.
func Account(ctx context.Context, homeserver, secret, user, password string) (string, error) {
	base := strings.TrimRight(homeserver, "/")
	client := &http.Client{Timeout: 30 * time.Second}
	var nonce struct {
		Nonce string `json:"nonce"`
	}
	if err := do(ctx, client, http.MethodGet, base+"/_synapse/admin/v1/register", "", nil, &nonce); err != nil {
		return "", fmt.Errorf("asking the homeserver for a nonce: %w", err)
	}
	body := map[string]any{"nonce": nonce.Nonce, "username": user, "password": password, "admin": false,
		"mac": mac(secret, nonce.Nonce, user, password)}
	var made struct {
		UserID      string `json:"user_id"`
		AccessToken string `json:"access_token"`
	}
	if err := do(ctx, client, http.MethodPost, base+"/_synapse/admin/v1/register", "", body, &made); err != nil {
		return "", err
	}
	if made.AccessToken != "" {
		if err := do(ctx, client, http.MethodPost, base+"/_matrix/client/v3/logout", made.AccessToken, map[string]any{}, nil); err != nil {
			return made.UserID, fmt.Errorf("made %s, but could not close the session registering opened: %w", made.UserID, err)
		}
	}
	return made.UserID, nil
}

// do sends one request and reads its answer, turning Matrix errors into
// errors, and an account in use into ErrInUse.
func do(ctx context.Context, client *http.Client, method, url, token string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Code    string `json:"errcode"`
			Message string `json:"error"`
		}
		json.Unmarshal(b, &e)
		if e.Code == "M_USER_IN_USE" {
			return ErrInUse
		}
		if e.Message == "" {
			e.Message = strings.TrimSpace(string(b))
		}
		return fmt.Errorf("the homeserver answered %d: %s %s", resp.StatusCode, e.Code, e.Message)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}
