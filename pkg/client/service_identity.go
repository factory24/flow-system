package client

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// ServiceIdentity is a ServiceTokenProvider where each service authenticates
// as its OWN Keycloak user account (username "service.<service-name>", created
// under the root businessId). Every inter-service call then carries the ORIGIN
// service's identity in the JWT (preferred_username = service.<name>), so calls
// can be traced back to the service that started them — the foundation for
// cross-service transaction tracing (Jaeger later).
//
// Flow on first GetToken (then cached until ~expiry):
//  1. password-grant login as service.<name> (login client)
//  2. if the account doesn't exist yet → bootstrap it via the Keycloak admin
//     API (admin client; create user under the root businessId, set a
//     deterministic password) and log in again.
//
// The password is derived as HMAC-SHA256(adminSecret, "flow-service:"+name):
// deterministic across restarts/replicas, never stored anywhere.
//
// ServiceIdentityConfig configures a per-service identity. Two separate
// Keycloak clients are involved (mirroring UserService):
//
//   - ClientID/ClientSecret — the LOGIN client (Direct Access Grants enabled)
//     used for the password-grant login as the service user. May be the same
//     public/confidential client end users log in with (KC.CLIENT_ID/SECRET).
//     A public login client can leave ClientSecret empty.
//   - AdminClientID/AdminClientSecret — the Keycloak admin USER's
//     username/password (NOT a client id/secret), used ONLY to bootstrap
//     (create) the service user via the built-in "admin-cli" client — exactly
//     how UserService authenticates (KC.ADMIN_CLIENT_ID/KC.ADMIN_CLIENT_SECRET).
//     The admin user needs manage-users in the realm. If left empty, bootstrap
//     is disabled and the service user must be pre-seeded.
type ServiceIdentityConfig struct {
	ServiceName       string
	BaseURL           string
	Realm             string
	RootBusinessID    string
	ClientID          string
	ClientSecret      string
	AdminClientID     string
	AdminClientSecret string
	// AccountType set on the bootstrapped service user (claim source for the
	// token's audience). Defaults to "root" — platform-wide system access.
	AccountType string
}

type ServiceIdentity struct {
	cfg ServiceIdentityConfig

	username string
	password string

	mu        sync.Mutex
	cached    string
	expiresAt time.Time
	// refresh renews the same identity-server session; a password login per renewal would open a new session each time.
	refresh          string
	refreshExpiresAt time.Time

	// After a failed attempt every caller gets lastErr until retryAt, so an identity-server outage costs one request per
	// backoff step per process instead of one (plus a bootstrap) per outbound call.
	lastErr  error
	retryAt  time.Time
	failures int

	httpClient *http.Client
}

// NewServiceIdentityFromEnv builds the per-service identity provider by reading
// the standard cluster env vars (KC.BASE_URL, KC.REALM, KC.CLIENT_ID,
// KC.CLIENT_SECRET, KC.ADMIN_CLIENT_ID, KC.ADMIN_CLIENT_SECRET,
// SYSTEM.ROOT_BUSINESS_ID). serviceName e.g. "device-service".
// Use this in main(); call NewServiceIdentity directly only when you need
// to override individual fields.
func NewServiceIdentityFromEnv(serviceName string) ServiceTokenProvider {
	return NewServiceIdentity(ServiceIdentityConfig{
		ServiceName:       serviceName,
		BaseURL:           os.Getenv("KC.BASE_URL"),
		Realm:             os.Getenv("KC.REALM"),
		RootBusinessID:    os.Getenv("SYSTEM.ROOT_BUSINESS_ID"),
		ClientID:          os.Getenv("KC.CLIENT_ID"),
		ClientSecret:      os.Getenv("KC.CLIENT_SECRET"),
		AdminClientID:     os.Getenv("KC.ADMIN_CLIENT_ID"),
		AdminClientSecret: os.Getenv("KC.ADMIN_CLIENT_SECRET"),
	})
}

// NewServiceIdentity builds the per-service identity provider. serviceName
// e.g. "water-credit-service" → Keycloak user "service.water-credit-service".
func NewServiceIdentity(cfg ServiceIdentityConfig) ServiceTokenProvider {
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")

	// Deterministic password derived from the admin secret (stable across
	// restarts/replicas, never stored). Falls back to the login secret if no
	// admin secret is configured.
	seed := cfg.AdminClientSecret
	if seed == "" {
		seed = cfg.ClientSecret
	}
	mac := hmac.New(sha256.New, []byte(seed))
	mac.Write([]byte("flow-service:" + cfg.ServiceName))

	return &ServiceIdentity{
		cfg:        cfg,
		username:   "service." + cfg.ServiceName,
		password:   hex.EncodeToString(mac.Sum(nil)),
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
}

func (s *ServiceIdentity) GetToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	if s.cached != "" && now.Add(30*time.Second).Before(s.expiresAt) {
		return s.cached, nil
	}
	if s.lastErr != nil && now.Before(s.retryAt) {
		// A still-valid token keeps serving while the identity server is down.
		if s.cached != "" && now.Before(s.expiresAt) {
			return s.cached, nil
		}
		return "", s.lastErr
	}

	if s.refresh != "" && now.Add(30*time.Second).Before(s.refreshExpiresAt) {
		if res, err := s.grant(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.refresh}}); err == nil {
			s.keep(res)
			return s.cached, nil
		}
		s.refresh = ""
	}

	res, err := s.login(ctx)
	if err != nil && errors.Is(err, errBadCredentials) {
		// The account is missing or its password drifted: bootstrap it. Any other failure (network, 5xx) is not the
		// account's fault, so it only backs off.
		log.Printf("service identity %q: login refused (%v) — bootstrapping account", s.username, err)
		if bootErr := s.ensureAccount(ctx); bootErr != nil {
			return "", s.fail(fmt.Errorf("service identity %q: bootstrap: %w", s.username, bootErr))
		}
		res, err = s.login(ctx)
	}
	if err != nil {
		return "", s.fail(fmt.Errorf("service identity %q: login: %w", s.username, err))
	}
	s.keep(res)
	log.Printf("service identity %q: authenticated ✓ (token valid for %ds)", s.username, res.ExpiresIn)
	return s.cached, nil
}

func (s *ServiceIdentity) keep(res *tokenResponse) {
	now := time.Now()
	s.lastErr, s.failures = nil, 0
	s.cached = res.AccessToken
	s.expiresAt = now.Add(time.Duration(res.ExpiresIn) * time.Second)
	s.refresh = res.RefreshToken
	s.refreshExpiresAt = now.Add(time.Duration(res.RefreshExpiresIn) * time.Second)
	if res.RefreshExpiresIn == 0 && res.RefreshToken != "" {
		s.refreshExpiresAt = now.Add(time.Duration(res.ExpiresIn) * time.Second)
	}
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int    `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	RefreshExpiresIn int    `json:"refresh_expires_in"`
}

var errBadCredentials = errors.New("credentials refused")

// fail records a failed attempt and schedules the next one: 1 s, 2 s, 4 s … up to 60 s.
func (s *ServiceIdentity) fail(err error) error {
	s.failures++
	wait := time.Second << min(s.failures-1, 6)
	if wait > time.Minute {
		wait = time.Minute
	}
	s.lastErr, s.retryAt = err, time.Now().Add(wait)
	return err
}

// login performs a password-grant login as the service user.
func (s *ServiceIdentity) login(ctx context.Context) (*tokenResponse, error) {
	return s.grant(ctx, url.Values{"grant_type": {"password"}, "username": {s.username}, "password": {s.password}})
}

func (s *ServiceIdentity) grant(ctx context.Context, data url.Values) (*tokenResponse, error) {
	data.Set("client_id", s.cfg.ClientID)
	if s.cfg.ClientSecret != "" {
		data.Set("client_secret", s.cfg.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL(), strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("login returned %s: %w", resp.Status, errBadCredentials)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("login returned %s", resp.Status)
	}
	var res tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return nil, err
	}
	return &res, nil
}

// ensureAccount creates (or repairs) the service user via the Keycloak admin
// API using the client's own service-account token, then sets the derived
// password. Idempotent: a 409 on create means the account already exists
// (e.g. password drifted after a secret rotation) and we just reset it.
func (s *ServiceIdentity) ensureAccount(ctx context.Context) error {
	if s.cfg.AdminClientID == "" {
		return fmt.Errorf("no admin client configured — pre-seed the %q user or set AdminClientID/AdminClientSecret", s.username)
	}
	adminToken, err := s.adminToken(ctx)
	if err != nil {
		return fmt.Errorf("admin token: %w", err)
	}

	// The service user must carry the SAME claim data as a normal user so the
	// receiving service treats a system-token call exactly like an authenticated
	// user (no public routes, no special-casing). accountType "root" gives it
	// platform-wide access; businessId scopes it to the root business. These
	// attributes only matter alongside the Keycloak protocol mappers that copy
	// them into the token (audience/businessId/role) — same mappers normal users
	// use. AccountType is overridable via cfg.AccountType.
	accountType := s.cfg.AccountType
	if accountType == "" {
		accountType = "root"
	}
	attributes := map[string][]string{
		"accountType": {accountType},
		"isService":   {"true"},
	}
	if s.cfg.RootBusinessID != "" {
		attributes["businessId"] = []string{s.cfg.RootBusinessID}
	}

	createBody, _ := json.Marshal(map[string]any{
		"username":   s.username,
		"enabled":    true,
		"firstName":  "Service",
		"lastName":   s.cfg.ServiceName,
		"attributes": attributes,
	})

	createURL := fmt.Sprintf("%s/admin/realms/%s/users", s.cfg.BaseURL, s.cfg.Realm)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, createURL, bytes.NewReader(createBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+adminToken)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	// 201 = created, 409 = already exists (we'll reset the password below).
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		return fmt.Errorf("create user returned %s", resp.Status)
	}

	userID, err := s.lookupUserID(ctx, adminToken)
	if err != nil {
		return fmt.Errorf("lookup user: %w", err)
	}

	passwordBody, _ := json.Marshal(map[string]any{
		"type":      "password",
		"value":     s.password,
		"temporary": false,
	})
	passwordURL := fmt.Sprintf("%s/admin/realms/%s/users/%s/reset-password", s.cfg.BaseURL, s.cfg.Realm, userID)
	req, err = http.NewRequestWithContext(ctx, http.MethodPut, passwordURL, bytes.NewReader(passwordBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+adminToken)

	resp, err = s.httpClient.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("set password returned %s", resp.Status)
	}

	log.Printf("service identity %q: account ready", s.username)
	return nil
}

func (s *ServiceIdentity) lookupUserID(ctx context.Context, adminToken string) (string, error) {
	lookupURL := fmt.Sprintf("%s/admin/realms/%s/users?username=%s&exact=true",
		s.cfg.BaseURL, s.cfg.Realm, url.QueryEscape(s.username))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, lookupURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+adminToken)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("user lookup returned %s", resp.Status)
	}

	var users []struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&users); err != nil {
		return "", err
	}
	for _, u := range users {
		if strings.EqualFold(u.Username, s.username) {
			return u.ID, nil
		}
	}
	return "", fmt.Errorf("user %q not found after create", s.username)
}

// adminToken gets a Keycloak admin token for the bootstrap calls, using the
// SAME mechanism UserService uses (gocloak LoginAdmin): a password grant via
// the built-in public "admin-cli" client, where AdminClientID/AdminClientSecret
// are the admin USER's username/password (i.e. KC.ADMIN_CLIENT_ID /
// KC.ADMIN_CLIENT_SECRET), authenticated against the configured realm.
func (s *ServiceIdentity) adminToken(ctx context.Context) (string, error) {
	data := url.Values{}
	data.Set("grant_type", "password")
	data.Set("client_id", "admin-cli")
	data.Set("username", s.cfg.AdminClientID)
	data.Set("password", s.cfg.AdminClientSecret)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL(), strings.NewReader(data.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("admin login (admin-cli password grant) returned %s", resp.Status)
	}

	var res struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", err
	}
	return res.AccessToken, nil
}

func (s *ServiceIdentity) tokenURL() string {
	return fmt.Sprintf("%s/realms/%s/protocol/openid-connect/token", s.cfg.BaseURL, s.cfg.Realm)
}
