package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func identityAgainst(t *testing.T, status *atomic.Int32, tokenCalls, adminCalls *atomic.Int32) *ServiceIdentity {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if strings.Contains(r.URL.Path, "/admin/") || r.PostForm.Get("username") != "service.x-service" {
			adminCalls.Add(1)
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		tokenCalls.Add(1)
		if code := int(status.Load()); code != http.StatusOK {
			http.Error(w, "down", code)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":300}`))
	}))
	t.Cleanup(srv.Close)
	return NewServiceIdentity(ServiceIdentityConfig{ServiceName: "x-service", BaseURL: srv.URL, Realm: "r", ClientID: "api", ClientSecret: "s", AdminClientID: "admin", AdminClientSecret: "p"}).(*ServiceIdentity)
}

func TestOutageBacksOffWithoutBootstrap(t *testing.T) {
	var status, tokens, admin atomic.Int32
	status.Store(http.StatusBadGateway)
	id := identityAgainst(t, &status, &tokens, &admin)
	for i := 0; i < 50; i++ {
		if _, err := id.GetToken(context.Background()); err == nil {
			t.Fatal("expected an error while the identity server is down")
		}
	}
	if tokens.Load() != 1 || admin.Load() != 0 {
		t.Fatalf("50 calls during an outage: %d token requests, %d admin requests; want 1 and 0", tokens.Load(), admin.Load())
	}
	status.Store(http.StatusOK)
	time.Sleep(1100 * time.Millisecond)
	if tok, err := id.GetToken(context.Background()); err != nil || tok != "tok" {
		t.Fatalf("after the backoff: %q %v", tok, err)
	}
	for i := 0; i < 20; i++ {
		_, _ = id.GetToken(context.Background())
	}
	if tokens.Load() != 2 {
		t.Fatalf("a cached token must serve every call: %d token requests", tokens.Load())
	}
}

func TestRefusedCredentialsBootstrapOnce(t *testing.T) {
	var status, tokens, admin atomic.Int32
	status.Store(http.StatusUnauthorized)
	id := identityAgainst(t, &status, &tokens, &admin)
	_, _ = id.GetToken(context.Background())
	_, _ = id.GetToken(context.Background())
	if admin.Load() == 0 {
		t.Fatal("refused credentials must try the bootstrap")
	}
	if tokens.Load() != 1 {
		t.Fatalf("the second call is inside the backoff: %d token requests", tokens.Load())
	}
}

func TestRenewalUsesTheRefreshTokenNotANewLogin(t *testing.T) {
	var logins, refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.PostForm.Get("grant_type") {
		case "password":
			logins.Add(1)
		case "refresh_token":
			if r.PostForm.Get("refresh_token") != "ref" {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			refreshes.Add(1)
		}
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":1,"refresh_token":"ref","refresh_expires_in":1800}`))
	}))
	t.Cleanup(srv.Close)
	s := NewServiceIdentity(ServiceIdentityConfig{ServiceName: "x-service", BaseURL: srv.URL, Realm: "r", ClientID: "api", ClientSecret: "s"}).(*ServiceIdentity)

	for i := 0; i < 3; i++ {
		if _, err := s.GetToken(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if logins.Load() != 1 || refreshes.Load() != 2 {
		t.Fatalf("logins %d refreshes %d, want 1 and 2", logins.Load(), refreshes.Load())
	}
}

func TestARefusedRefreshFallsBackToOneLogin(t *testing.T) {
	var logins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("grant_type") == "refresh_token" {
			http.Error(w, "expired", http.StatusBadRequest)
			return
		}
		logins.Add(1)
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":1,"refresh_token":"ref","refresh_expires_in":1800}`))
	}))
	t.Cleanup(srv.Close)
	s := NewServiceIdentity(ServiceIdentityConfig{ServiceName: "x-service", BaseURL: srv.URL, Realm: "r", ClientID: "api", ClientSecret: "s"}).(*ServiceIdentity)
	_, _ = s.GetToken(context.Background())
	if _, err := s.GetToken(context.Background()); err != nil {
		t.Fatal(err)
	}
	if logins.Load() != 2 {
		t.Fatalf("logins %d, want 2", logins.Load())
	}
}
