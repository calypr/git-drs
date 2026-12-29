package request

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"github.com/calypr/syfon/client/apierror"
)

// RetryRead retries idempotent HTTP reads, including queries that use POST.
func RetryRead[T any](ctx context.Context, read func() (T, error)) (T, error) {
	const attempts = 4
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, err
		}
		value, err := read()
		if err == nil || attempt+1 == attempts {
			return value, err
		}
		delay := (200 * time.Millisecond) << attempt
		delay += rand.N(delay / 2)
		var response *apierror.APIError
		if errors.As(err, &response) {
			switch response.Status {
			case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
				http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			default:
				return value, err
			}
			if raw := response.Headers.Get("Retry-After"); raw != "" {
				if seconds, parseErr := strconv.ParseUint(raw, 10, 32); parseErr == nil {
					delay = max(delay, time.Duration(seconds)*time.Second)
				} else if date, parseErr := http.ParseTime(raw); parseErr == nil {
					delay = max(delay, time.Until(date))
				}
				if delay > 30*time.Second {
					return value, err
				}
			}
		} else {
			var networkErr net.Error
			if !(errors.As(err, &networkErr) && networkErr.Timeout()) &&
				!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) &&
				!errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.ECONNREFUSED) &&
				!errors.Is(err, syscall.EPIPE) {
				return value, err
			}
		}
		select {
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		case <-time.After(delay):
		}
	}
}
