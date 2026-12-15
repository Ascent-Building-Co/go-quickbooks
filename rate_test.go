package quickbooks

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRealmRateLimiterDelay(t *testing.T) {
	m, err := NewRealmRateLimiter(RateLimitConfig{BatchPerMinute: 60, BatchBurst: 2})
	if err != nil {
		t.Fatal(err)
	}
	batch := RequestScope{RealmID: "realm-1", Endpoint: "batch", IsBatch: true}
	query := RequestScope{RealmID: "realm-1", Endpoint: "query"}

	if d := m.Delay(batch); d != 0 {
		t.Fatalf("a fresh realm should have no delay, got %v", d)
	}
	for range 2 {
		release, err := m.Acquire(context.Background(), batch)
		if err != nil {
			t.Fatal(err)
		}
		release()
	}

	// The batch burst is spent; at 60 a minute the next token is about a
	// second away. General requests are unaffected.
	if d := m.Delay(batch); d < 900*time.Millisecond || d > time.Second {
		t.Fatalf("want about a second until the next batch call, got %v", d)
	}
	if d := m.Delay(query); d != 0 {
		t.Fatalf("general requests should not wait, got %v", d)
	}
	// Delay takes no token: asking again gives the same answer.
	if d := m.Delay(batch); d < 800*time.Millisecond {
		t.Fatalf("Delay should not take a token, got %v", d)
	}
	if d := m.Delay(RequestScope{RealmID: "realm-2", IsBatch: true}); d != 0 {
		t.Fatalf("another realm has its own allowance, got %v", d)
	}
}

// A wait for a token that the request's deadline can't cover is refused at
// once, and says it is the limiter's: a caller can tell it from a failure.
func TestAcquireThatCannotWaitSaysSo(t *testing.T) {
	limiter, err := NewRealmRateLimiter(RateLimitConfig{GeneralPerMinute: 1, GeneralBurst: 1})
	require.NoError(t, err)
	scope := RequestScope{RealmID: "realm"}
	release, err := limiter.Acquire(context.Background(), scope)
	require.NoError(t, err)
	release()

	// The next token is a minute off, and the request has a second.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	began := time.Now()
	_, err = limiter.Acquire(ctx, scope)
	assert.ErrorIs(t, err, ErrRateLimitWait)
	assert.Less(t, time.Since(began), 500*time.Millisecond)

	// A request that was ended is that, and not the limiter's refusal.
	ended, end := context.WithCancel(context.Background())
	end()
	_, err = limiter.Acquire(ended, scope)
	assert.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, ErrRateLimitWait)
}
