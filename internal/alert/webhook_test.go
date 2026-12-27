package alert

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestValidateWebhookURL(t *testing.T) {
	cases := []struct {
		name string
		url  string
		ok   bool
	}{
		{"https", "https://mm.example.com/hooks/abc", true},
		{"http", "http://127.0.0.1:8065/hooks/abc", true},
		{"empty", "", false},
		{"no scheme", "mm.example.com/hooks/abc", false},
		{"wrong scheme", "ftp://mm.example.com/hooks/abc", false},
		{"no host", "https:///hooks/abc", false},
		{"bad url", "http://[::1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWebhookURL(tc.url)
			if tc.ok && err != nil {
				t.Fatalf("ValidateWebhookURL(%q) = %v", tc.url, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("ValidateWebhookURL(%q) accepted", tc.url)
			}
		})
	}
}

func TestWebhookPostsJSON(t *testing.T) {
	type gotReq struct {
		method      string
		contentType string
		body        []byte
	}
	got := make(chan gotReq, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- gotReq{r.Method, r.Header.Get("Content-Type"), body}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := Webhook(srv.URL+"/hooks/secret-path-token")(context.Background(), "hello"); err != nil {
		t.Fatalf("Webhook: %v", err)
	}
	r := <-got
	if r.method != http.MethodPost {
		t.Fatalf("method=%q, want POST", r.method)
	}
	if r.contentType != "application/json" {
		t.Fatalf("Content-Type=%q, want application/json", r.contentType)
	}
	var payload map[string]string
	if err := json.Unmarshal(r.body, &payload); err != nil {
		t.Fatalf("body %q: %v", r.body, err)
	}
	if len(payload) != 1 || payload["text"] != "hello" {
		t.Fatalf("payload=%v", payload)
	}
}

func TestWebhookErrors(t *testing.T) {
	const secretPath = "/hooks/secret-token-xyz"
	noSecret := func(t *testing.T, err error) {
		t.Helper()
		if err != nil && strings.Contains(err.Error(), secretPath) {
			t.Fatalf("error leaks webhook path: %q", err)
		}
	}

	t.Run("non-2xx includes status and body", func(t *testing.T) {
		cases := []struct {
			status int
			body   string
		}{
			{http.StatusInternalServerError, "upstream rejected\n"},
			{http.StatusForbidden, "forbidden"},
		}
		for _, tc := range cases {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			err := Webhook(srv.URL+secretPath)(context.Background(), "hello")
			srv.Close()
			if err == nil {
				t.Fatalf("status %d accepted", tc.status)
			}
			noSecret(t, err)
			if want := fmt.Sprintf("webhook: HTTP %d: %s", tc.status, strings.TrimSpace(tc.body)); err.Error() != want {
				t.Fatalf("error %q, want %q", err, want)
			}
		}
	})

	t.Run("redirect is an error", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if r.URL.Path == "/login" {
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, "/login", http.StatusFound)
		}))
		err := Webhook(srv.URL+secretPath)(context.Background(), "hello")
		srv.Close()
		if err == nil {
			t.Fatal("redirect accepted")
		}
		if !strings.Contains(err.Error(), "302") {
			t.Fatalf("redirect error %q missing status 302", err)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("redirect followed: %d requests", got)
		}
		noSecret(t, err)
	})

	t.Run("connection failure is an error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		hookURL := srv.URL + secretPath
		srv.Close()
		err := Webhook(hookURL)(context.Background(), "hello")
		if err == nil {
			t.Fatal("connection failure accepted")
		}
		noSecret(t, err)
	})

	t.Run("invalid url is an error", func(t *testing.T) {
		err := Webhook("http://[::1"+secretPath)(context.Background(), "hello")
		if err == nil {
			t.Fatal("invalid URL accepted")
		}
		noSecret(t, err)
	})
}
