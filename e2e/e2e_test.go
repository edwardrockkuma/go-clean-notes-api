//go:build e2e

// End-to-end acceptance for the local stack (backend-harness ticket GCN-9):
// real Keycloak tokens against the real API, with a real PostgreSQL behind it.
//
// The tag keeps this package out of `./...`, so `go test -race ./...` stays
// green when nothing is running. `make e2e` brings the stack up, waits for
// /readyz and runs these with -tags e2e; the stack is left running.
//
// The stack is not reset between runs, so nothing here assumes an empty
// database. Passwords are read from deploy/keycloak/realm.json, the one place
// they are written down.
package e2e_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	tokenPath = "/realms/notes/protocol/openid-connect/token"

	// maxPages bounds the walk through GET /notes?scope=all: the stack is kept
	// between runs, so the new note is not always on the first page.
	maxPages = 50
)

var (
	apiURL      = cmp.Or(os.Getenv("E2E_API_URL"), "http://localhost:8082")
	keycloakURL = cmp.Or(os.Getenv("E2E_KEYCLOAK_URL"), "http://localhost:8081")

	httpClient = &http.Client{Timeout: 10 * time.Second}
)

type response struct {
	status int
	header http.Header
	body   []byte
}

func send(req *http.Request) (res response, err error) {
	resp, err := httpClient.Do(req)
	if err != nil {
		return response{}, err
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	return response{status: resp.StatusCode, header: resp.Header, body: body}, err
}

// do calls the API. token may be empty; body, when not nil, is sent as JSON.
func do(ctx context.Context, token, method, path string, body any) (response, error) {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return response{}, err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiURL+path, reader)
	if err != nil {
		return response{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return send(req)
}

// call is do for the test's own steps: any transport error ends the test.
func call(t *testing.T, token, method, path string, body any) response {
	t.Helper()
	res, err := do(t.Context(), token, method, path, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return res
}

func wantStatus(t *testing.T, step string, res response, want int) {
	t.Helper()
	if res.status != want {
		t.Fatalf("%s: status %d, want %d; body: %s", step, res.status, want, res.body)
	}
}

// realmPassword reads a user's password from the realm import.
func realmPassword(t *testing.T, user string) string {
	t.Helper()
	data, err := os.ReadFile("../deploy/keycloak/realm.json")
	if err != nil {
		t.Fatalf("read realm.json: %v", err)
	}
	var realm struct {
		Users []struct {
			Username    string `json:"username"`
			Credentials []struct {
				Value string `json:"value"`
			} `json:"credentials"`
		} `json:"users"`
	}
	if err := json.Unmarshal(data, &realm); err != nil {
		t.Fatalf("parse realm.json: %v", err)
	}
	for _, u := range realm.Users {
		if u.Username == user && len(u.Credentials) > 0 {
			return u.Credentials[0].Value
		}
	}
	t.Fatalf("realm.json has no password for user %q", user)
	return ""
}

// accessToken does a password grant for user as the notes-cli client.
func accessToken(t *testing.T, user string) string {
	t.Helper()
	form := url.Values{
		"grant_type": {"password"},
		"client_id":  {"notes-cli"},
		"username":   {user},
		"password":   {realmPassword(t, user)},
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, keycloakURL+tokenPath, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("token request for %s: %v", user, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := send(req)
	if err != nil {
		t.Fatalf("token request for %s: %v", user, err)
	}
	wantStatus(t, "token for "+user, res, http.StatusOK)

	var granted struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(res.body, &granted); err != nil || granted.AccessToken == "" {
		t.Fatalf("token for %s: no access_token in the response (%v): %s", user, err, res.body)
	}
	return granted.AccessToken
}

// subject reads the sub claim of a JWT. The signature is not checked: this is
// only how the test learns bob's id, and the API verifies the token itself.
func subject(t *testing.T, token string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("access token has %d dot-separated parts, want 3", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode the access token payload: %v", err)
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Sub == "" {
		t.Fatalf("access token has no sub claim (%v): %s", err, payload)
	}
	return claims.Sub
}

// listedByAdmin walks GET /notes?scope=all until it finds id.
func listedByAdmin(t *testing.T, token, id string) bool {
	t.Helper()
	cursor := ""
	for range maxPages {
		path := "/notes?scope=all&limit=100"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		res := call(t, token, http.MethodGet, path, nil)
		wantStatus(t, "admin lists all notes", res, http.StatusOK)

		var page struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
			NextCursor string `json:"next_cursor"`
		}
		if err := json.Unmarshal(res.body, &page); err != nil {
			t.Fatalf("admin lists all notes: %v: %s", err, res.body)
		}
		for _, item := range page.Items {
			if item.ID == id {
				return true
			}
		}
		if page.NextCursor == "" {
			return false
		}
		cursor = page.NextCursor
	}
	return false
}

func TestAcceptanceFlow(t *testing.T) {
	alice, bob, admin := accessToken(t, "alice"), accessToken(t, "bob"), accessToken(t, "admin")
	bobID := subject(t, bob)

	// 1. alice creates a note.
	const title = "e2e note"
	res := call(t, alice, http.MethodPost, "/notes", map[string]string{"title": title, "body": "written by the end-to-end test"})
	wantStatus(t, "alice creates a note", res, http.StatusCreated)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(res.body, &created); err != nil || created.ID == "" {
		t.Fatalf("alice creates a note: no id in the response (%v): %s", err, res.body)
	}
	notePath := "/notes/" + created.ID

	// A run that fails half way must not leave its note behind. After step 6
	// the note is gone already and this is a harmless 404.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, _ = do(ctx, alice, http.MethodDelete, notePath, nil)
	})

	// 2. alice shares it with bob.
	res = call(t, alice, http.MethodPut, fmt.Sprintf("%s/shares/%s", notePath, url.PathEscape(bobID)), nil)
	wantStatus(t, "alice shares the note with bob", res, http.StatusNoContent)

	// 3. bob can read it.
	res = call(t, bob, http.MethodGet, notePath, nil)
	wantStatus(t, "bob reads the shared note", res, http.StatusOK)
	var read struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal(res.body, &read); err != nil || read.Title != title {
		t.Fatalf("bob reads the shared note: title = %q (%v), want %q", read.Title, err, title)
	}

	// 4. bob may read but not change it. The body must be valid, or the
	// contract check answers 400 before the handler can answer 403.
	res = call(t, bob, http.MethodPatch, notePath, map[string]string{"title": "changed by bob"})
	wantStatus(t, "bob patches the note", res, http.StatusForbidden)

	// 5. the admin sees it in the list of every note.
	if !listedByAdmin(t, admin, created.ID) {
		t.Fatalf("admin did not find note %s in GET /notes?scope=all", created.ID)
	}

	// 6. alice deletes it.
	res = call(t, alice, http.MethodDelete, notePath, nil)
	wantStatus(t, "alice deletes the note", res, http.StatusNoContent)

	// 7. it is gone for bob.
	res = call(t, bob, http.MethodGet, notePath, nil)
	wantStatus(t, "bob reads the deleted note", res, http.StatusNotFound)
}

func TestNoTokenIs401(t *testing.T) {
	res := call(t, "", http.MethodGet, "/notes", nil)
	wantStatus(t, "GET /notes without a token", res, http.StatusUnauthorized)
	if got := res.header.Get("Content-Type"); !strings.HasPrefix(got, "application/problem+json") {
		t.Errorf("Content-Type = %q, want application/problem+json", got)
	}
}
