package internal

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"time"
)

const (
	defaultRetryAttempts = 6
	minRetryDelay        = 1000 * time.Millisecond
	maxRetryDelay        = 60000 * time.Millisecond
)

// RetryOption adapts the behavior the *Retrier.
type RetryOption func(*retryOptions)

// RetryFunc is a retryable HTTP function call (i.e. *http.Client.Do).
type RetryFunc func(*http.Request) (*http.Response, error)

// WithMaxAttempts configures the maximum number of attempts
// of the *Retrier.
func WithMaxAttempts(attempts uint) RetryOption {
	return func(opts *retryOptions) {
		opts.attempts = attempts
	}
}

// WithDisableRetries disables retry attempts entirely. The request is issued
// exactly once. Distinct from WithMaxAttempts(0), which falls through to the
// default.
func WithDisableRetries() RetryOption {
	return func(opts *retryOptions) {
		opts.disabled = true
	}
}

func buildRetryOptions(maxAttempts uint, disableRetries bool) []RetryOption {
	var opts []RetryOption
	if maxAttempts > 0 {
		opts = append(opts, WithMaxAttempts(maxAttempts))
	}
	if disableRetries {
		opts = append(opts, WithDisableRetries())
	}
	return opts
}

// Retrier retries failed requests a configurable number of times with an
// exponential back-off between each retry.
type Retrier struct {
	attempts uint
	disabled bool
}

// NewRetrier constructs a new *Retrier with the given options, if any.
func NewRetrier(opts ...RetryOption) *Retrier {
	options := new(retryOptions)
	for _, opt := range opts {
		opt(options)
	}
	attempts := uint(defaultRetryAttempts)
	if options.attempts > 0 {
		attempts = options.attempts
	}
	return &Retrier{
		attempts: attempts,
		disabled: options.disabled,
	}
}

// Run issues the request and, upon failure, retries the request if possible.
//
// The request will be retried as long as the request is deemed retryable and the
// number of retry attempts has not grown larger than the configured retry limit.
func (r *Retrier) Run(
	fn RetryFunc,
	request *http.Request,
	errorDecoder ErrorDecoder,
	opts ...RetryOption,
) (*http.Response, error) {
	options := new(retryOptions)
	for _, opt := range opts {
		opt(options)
	}
	maxRetryAttempts := r.attempts
	if options.attempts > 0 {
		maxRetryAttempts = options.attempts
	}
	if r.disabled || options.disabled {
		maxRetryAttempts = 1
	}
	var (
		retryAttempt  uint
		previousError error
	)
	return r.run(
		fn,
		request,
		errorDecoder,
		maxRetryAttempts,
		retryAttempt,
		previousError,
	)
}

func (r *Retrier) run(
	fn RetryFunc,
	request *http.Request,
	errorDecoder ErrorDecoder,
	maxRetryAttempts uint,
	retryAttempt uint,
	previousError error,
) (*http.Response, error) {
	if retryAttempt >= maxRetryAttempts {
		return nil, previousError
	}

	// If the call has been cancelled, don't issue the request.
	if err := request.Context().Err(); err != nil {
		return nil, err
	}

	// Reset the request body for retries since the body may have already been read.
	if retryAttempt > 0 && request.GetBody != nil {
		requestBody, err := request.GetBody()
		if err != nil {
			return nil, err
		}
		request.Body = requestBody
	}

	response, err := fn(request)
	if err != nil {
		return nil, err
	}

	if retryAttempt+1 < maxRetryAttempts && r.shouldRetry(response) {
		defer func() { _ = response.Body.Close() }()

		delay, err := r.retryDelay(response, retryAttempt)
		if err != nil {
			return nil, err
		}

		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-request.Context().Done():
			return nil, request.Context().Err()
		case <-timer.C:
		}

		body, err := decompressedResponseBody(response)
		if err != nil {
			return nil, err
		}

		return r.run(
			fn,
			request,
			errorDecoder,
			maxRetryAttempts,
			retryAttempt+1,
			decodeError(response, body, errorDecoder),
		)
	}

	return response, nil
}

// maxErrorEnvelopeBytes is more than a LoonFS error envelope takes.
const maxErrorEnvelopeBytes = 1 << 20

// shouldRetry reports whether the request is sent again. An error response
// with the LoonFS error envelope is from LoonFS, and it asks for a resend
// with Retry-After. Any other error response, such as one from a proxy or a
// load balancer, is resent by its status. The two rules differ when one of
// Retry-After and a resent status is present without the other, so the
// check reads the body in that case alone.
func (r *Retrier) shouldRetry(response *http.Response) bool {
	if response.StatusCode < http.StatusBadRequest {
		return false
	}
	hasRetryAfter := response.Header.Get("Retry-After") != ""
	hasResentStatus := false
	switch response.StatusCode {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		hasResentStatus = true
	}
	if hasRetryAfter != hasResentStatus && hasErrorEnvelope(response) {
		return hasRetryAfter
	}
	return hasResentStatus
}

// hasErrorEnvelope reports whether the response's body is the LoonFS error
// envelope, a JSON object with a code and a message. It reads the start of
// the body and puts those bytes back in front of the bytes it didn't read,
// so the caller can still read the response.
func hasErrorEnvelope(response *http.Response) bool {
	rest := response.Body
	start, err := io.ReadAll(io.LimitReader(rest, maxErrorEnvelopeBytes))
	response.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(start), rest), rest}
	if err != nil {
		return false
	}
	body, err := decompressedResponseBody(&http.Response{
		Header:       response.Header,
		Uncompressed: response.Uncompressed,
		Body:         io.NopCloser(bytes.NewReader(start)),
	})
	if err != nil {
		return false
	}
	var envelope struct {
		Code    *string `json:"code"`
		Message *string `json:"message"`
	}
	return json.NewDecoder(body).Decode(&envelope) == nil && envelope.Code != nil && envelope.Message != nil
}

// retryDelay calculates the delay time based on response headers,
// falling back to exponential backoff if no headers are present.
func (r *Retrier) retryDelay(response *http.Response, retryAttempt uint) (time.Duration, error) {
	// Check for Retry-After header first (RFC 7231), applying no jitter
	if retryAfter := response.Header.Get("Retry-After"); retryAfter != "" {
		// Parse as number of seconds...
		if seconds, err := strconv.Atoi(retryAfter); err == nil {
			delay := time.Duration(seconds) * time.Second
			if delay > 0 {
				if delay > maxRetryDelay {
					delay = maxRetryDelay
				}
				return delay, nil
			}
		}

		// ...or as an HTTP date; both are valid
		if retryTime, err := time.Parse(time.RFC1123, retryAfter); err == nil {
			delay := time.Until(retryTime)
			if delay > 0 {
				if delay > maxRetryDelay {
					delay = maxRetryDelay
				}
				return delay, nil
			}
		}
	}

	// Then check for industry-standard X-RateLimit-Reset header, applying positive jitter
	if rateLimitReset := response.Header.Get("X-RateLimit-Reset"); rateLimitReset != "" {
		if resetTimestamp, err := strconv.ParseInt(rateLimitReset, 10, 64); err == nil {
			// Assume Unix timestamp in seconds
			resetTime := time.Unix(resetTimestamp, 0)
			delay := time.Until(resetTime)
			if delay > 0 {
				if delay > maxRetryDelay {
					delay = maxRetryDelay
				}
				return r.addPositiveJitter(delay)
			}
		}
	}

	// Fall back to exponential backoff
	return r.exponentialBackoff(retryAttempt)
}

// exponentialBackoff calculates the delay time based on the retry attempt
// and applies symmetric jitter (±10% around the delay).
func (r *Retrier) exponentialBackoff(retryAttempt uint) (time.Duration, error) {
	if retryAttempt > 63 { // 2^63+ would overflow uint64
		retryAttempt = 63
	}

	delay := minRetryDelay << retryAttempt
	if delay > maxRetryDelay {
		delay = maxRetryDelay
	}

	return r.addSymmetricJitter(delay)
}

// addJitterWithRange applies jitter to the given delay.
// minPercent and maxPercent define the jitter range (e.g., 100, 120 for +0% to +20%).
func (r *Retrier) addJitterWithRange(delay time.Duration, minPercent, maxPercent int) (time.Duration, error) {
	jitterRange := big.NewInt(int64(delay * time.Duration(maxPercent-minPercent) / 100))
	jitter, err := rand.Int(rand.Reader, jitterRange)
	if err != nil {
		return 0, err
	}

	jitteredDelay := delay + time.Duration(jitter.Int64()) + delay*time.Duration(minPercent-100)/100
	if jitteredDelay < minRetryDelay {
		jitteredDelay = minRetryDelay
	}
	if jitteredDelay > maxRetryDelay {
		jitteredDelay = maxRetryDelay
	}
	return jitteredDelay, nil
}

// addPositiveJitter applies positive jitter to the given delay (100%-120% range).
func (r *Retrier) addPositiveJitter(delay time.Duration) (time.Duration, error) {
	return r.addJitterWithRange(delay, 100, 120)
}

// addSymmetricJitter applies symmetric jitter to the given delay (90%-110% range).
func (r *Retrier) addSymmetricJitter(delay time.Duration) (time.Duration, error) {
	return r.addJitterWithRange(delay, 90, 110)
}

type retryOptions struct {
	attempts uint
	disabled bool
}
