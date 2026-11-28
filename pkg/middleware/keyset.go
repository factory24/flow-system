package middleware

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// keyRefreshEvery is how often a token signed with a key this pod has not seen may make it fetch the identity server's key set
// again. go-oidc refetches on every unknown key id, so without this a stream of forged tokens costs one key-set request each.
const keyRefreshEvery = time.Minute

var errUnknownKey = errors.New("token signed with an unknown key")

// limitedKeySet verifies against the identity server's published keys, cached by go-oidc, and lets an unknown key id trigger
// at most one refetch per keyRefreshEvery, also after a failed fetch (backoff).
type limitedKeySet struct {
	remote oidc.KeySet
	now    func() time.Time

	mu      sync.Mutex
	known   map[string]bool
	lastTry time.Time
}

func newLimitedKeySet(remote oidc.KeySet) *limitedKeySet {
	return &limitedKeySet{remote: remote, now: time.Now, known: map[string]bool{}}
}

func keyID(jwt string) string {
	head, _, ok := strings.Cut(jwt, ".")
	if !ok {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return ""
	}
	var h struct {
		Kid string `json:"kid"`
	}
	if json.Unmarshal(raw, &h) != nil {
		return ""
	}
	return h.Kid
}

func (k *limitedKeySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	kid := keyID(jwt)
	k.mu.Lock()
	seen := k.known[kid]
	if !seen {
		if !k.lastTry.IsZero() && k.now().Sub(k.lastTry) < keyRefreshEvery {
			k.mu.Unlock()
			return nil, errUnknownKey
		}
		k.lastTry = k.now()
	}
	k.mu.Unlock()

	payload, err := k.remote.VerifySignature(ctx, jwt)
	if err == nil && !seen {
		k.mu.Lock()
		k.known[kid] = true
		k.mu.Unlock()
	}
	return payload, err
}
