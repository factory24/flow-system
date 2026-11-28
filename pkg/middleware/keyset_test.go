package middleware

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

type countingKeys struct {
	calls int
	good  map[string]bool
}

func (c *countingKeys) VerifySignature(_ context.Context, jwt string) ([]byte, error) {
	c.calls++
	if c.good[keyID(jwt)] {
		return []byte(`{}`), nil
	}
	return nil, errors.New("no such key")
}

func jwtWithKid(kid string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"`+kid+`"}`)) + ".e30.sig"
}

func TestUnknownKeyRefetchesAtMostOncePerMinute(t *testing.T) {
	remote := &countingKeys{good: map[string]bool{"k1": true}}
	ks := newLimitedKeySet(remote)
	clock := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	ks.now = func() time.Time { return clock }

	for i := 0; i < 100; i++ {
		_, _ = ks.VerifySignature(context.Background(), jwtWithKid("forged"))
	}
	if remote.calls != 1 {
		t.Fatalf("100 forged tokens made %d key-set lookups; want 1", remote.calls)
	}
	clock = clock.Add(61 * time.Second)
	if _, err := ks.VerifySignature(context.Background(), jwtWithKid("k1")); err != nil {
		t.Fatalf("a real key after the window: %v", err)
	}
	for i := 0; i < 50; i++ {
		if _, err := ks.VerifySignature(context.Background(), jwtWithKid("k1")); err != nil {
			t.Fatal(err)
		}
	}
	if remote.calls != 52 {
		t.Fatalf("known key verifications go straight to the cached key set: %d calls", remote.calls)
	}
	if _, err := ks.VerifySignature(context.Background(), jwtWithKid("other")); !errors.Is(err, errUnknownKey) {
		t.Fatalf("an unknown key inside the window is refused without a lookup: %v", err)
	}
}
