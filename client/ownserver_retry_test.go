package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fastMetadataRetry(t *testing.T, attempts int) {
	t.Helper()
	oa, od := MetadataAttempts, MetadataRetryDelay
	MetadataAttempts, MetadataRetryDelay = attempts, time.Millisecond
	t.Cleanup(func() { MetadataAttempts, MetadataRetryDelay = oa, od })
}

func TestOwnServerIDRetryRecoversFromATransientFailure(t *testing.T) {
	fastMetadataRetry(t, 4)
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, `{"uuid":"`+offProvID+`"}`)
	}))
	defer s.Close()
	id, err := OwnServerIDRetry(context.Background(), "", s.URL)
	require.NoError(t, err)
	assert.Equal(t, offProvID, id)
	assert.EqualValues(t, 3, calls.Load())
}

func TestOwnServerIDRetryGivesUpAfterTheAttempts(t *testing.T) {
	fastMetadataRetry(t, 3)
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer s.Close()
	_, err := OwnServerIDRetry(context.Background(), "", s.URL)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "after 3 attempts")
	assert.Contains(t, err.Error(), "HTTP 404")
	assert.EqualValues(t, 3, calls.Load())
}

func TestOwnServerIDRetryDoesNotRetryAConfiguredID(t *testing.T) {
	fastMetadataRetry(t, 4)
	id, err := OwnServerIDRetry(context.Background(), offProvID, "http://127.0.0.1:1/unreachable")
	require.NoError(t, err)
	assert.Equal(t, offProvID, id)
	_, err = OwnServerIDRetry(context.Background(), "my-server", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider_server_id")
	assert.NotContains(t, err.Error(), "attempts", "a bad configured id is not a transient failure")
}

func TestOwnServerIDRetryStopsWhenTheContextEnds(t *testing.T) {
	oa, od := MetadataAttempts, MetadataRetryDelay
	MetadataAttempts, MetadataRetryDelay = 5, time.Hour
	t.Cleanup(func() { MetadataAttempts, MetadataRetryDelay = oa, od })
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := OwnServerIDRetry(ctx, "", s.URL)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}
