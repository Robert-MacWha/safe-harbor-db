package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errRPCRequestBudget = errors.New("per-chain RPC request budget exhausted")
var errRPCDeadline = errors.New("RPC request deadline exceeded")

type rpcRetriesExhausted struct {
	status int
}

func (e *rpcRetriesExhausted) Error() string {
	if e.status != 0 {
		return fmt.Sprintf("RPC HTTP status %d after retries", e.status)
	}
	return "RPC request timed out after retries"
}

type rpcTransport struct {
	chain             int
	delay             time.Duration
	mu                sync.Mutex
	next              time.Time
	requests, retries uint64
	budget            uint64
}

func (t *rpcTransport) report(start time.Time, operation string) {
	slog.Info("RPC summary", "operation", operation, "chain", t.chain, "requests", t.requests, "retries", t.retries, "budget", t.budget, "duration", time.Since(start).Round(time.Millisecond))
}

func (t *rpcTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var response *http.Response
	var payload []byte
	var requestErr error
	for attempt := 0; attempt < 5; attempt++ {
		if t.budget > 0 && t.requests >= t.budget {
			if attempt == 0 {
				req.Body.Close()
			}
			return nil, errRPCRequestBudget
		}
		if err := waitRPC(req.Context(), time.Until(t.next)); err != nil {
			if attempt == 0 {
				req.Body.Close()
			}
			return nil, err
		}
		ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
		call := req.Clone(ctx)
		if attempt > 0 {
			var err error
			call.Body, err = req.GetBody()
			if err != nil {
				cancel()
				return nil, err
			}
		}
		if attempt > 0 {
			t.retries++
		}
		t.requests++
		response, requestErr = http.DefaultTransport.RoundTrip(call)
		if requestErr == nil {
			payload, requestErr = io.ReadAll(response.Body)
			response.Body.Close()
		}
		cancel()
		t.next = time.Now().Add(t.delay)
		if req.Context().Err() != nil {
			return nil, req.Context().Err()
		}

		retryable := retryableRPCTransport(requestErr)
		if requestErr == nil {
			retryable = response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 ||
				response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusOK && rpcBodyThrottled(payload)
		}
		if !retryable {
			break
		}
		backoff := time.Second << attempt
		wait := backoff/2 + time.Duration(rand.Int64N(int64(backoff/2)))
		statusCode := 0
		if response != nil {
			statusCode = response.StatusCode
			if statusCode == http.StatusOK {
				statusCode = http.StatusTooManyRequests
			}
			wait = max(wait, retryAfter(response.Header.Get("Retry-After"), time.Now()))
		}
		t.next = time.Now().Add(max(wait, t.delay))
		if attempt == 4 {
			return nil, &rpcRetriesExhausted{status: statusCode}
		}
		slog.Warn("Retrying RPC request", "chain", t.chain, "httpStatus", statusCode, "attempt", attempt+1, "delay", wait.Round(time.Millisecond))
	}
	if requestErr != nil {
		return nil, requestErr
	}
	response.Body = io.NopCloser(bytes.NewReader(payload))
	return response, nil
}

func retryableRPCTransport(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &timeout) && timeout.Timeout()
}

func rpcBodyThrottled(payload []byte) bool {
	if !bytes.Contains(payload, []byte(`"error"`)) {
		return false
	}
	var rpcResponse struct {
		Error *struct {
			Code    int
			Message string
		}
	}
	if json.Unmarshal(payload, &rpcResponse) != nil || rpcResponse.Error == nil {
		return false
	}
	message := strings.ToLower(rpcResponse.Error.Message)
	return rpcResponse.Error.Code == 429 || strings.Contains(message, "rate limit") ||
		strings.Contains(message, "too many requests") || strings.Contains(message, "request limit reached")
}

func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 31); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		return when.Sub(now)
	}
	return 0
}

func waitRPC(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil || delay <= 0 {
		return err
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func chainRPCSetting(name string, chain int, fallback uint64) (uint64, error) {
	chainVar := fmt.Sprintf("%s_%d", name, chain)
	for _, key := range []string{chainVar, name} {
		if value := os.Getenv(key); value != "" {
			result, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				return 0, fmt.Errorf("%s must be a nonnegative integer", key)
			}
			return result, nil
		}
	}
	return fallback, nil
}

func chainRPCTransport(chain int) (*rpcTransport, error) {
	delay, err := chainRPCSetting("RPC_DELAY_MS", chain, 200)
	if err != nil {
		return nil, err
	}
	return &rpcTransport{chain: chain, delay: time.Duration(delay) * time.Millisecond}, nil
}
