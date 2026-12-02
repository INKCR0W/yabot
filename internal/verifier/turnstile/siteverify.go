package turnstile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	defaultEndpoint  = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	maxResponseBytes = 16 << 10
)

type siteverifyResponse struct {
	Success     *bool           `json:"success"`
	Hostname    string          `json:"hostname"`
	Action      string          `json:"action"`
	CData       string          `json:"cdata"`
	ChallengeTS json.RawMessage `json:"challenge_ts"`
	ErrorCodes  []string        `json:"error-codes"`
}

func siteverifyEndpoint(endpoint string) (string, error) {
	if endpoint == "" {
		return defaultEndpoint, nil
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || strings.Contains(endpoint, "#") {
		return "", errors.New("turnstile endpoint must be an absolute HTTP or HTTPS URL without credentials, query, or fragment")
	}
	return endpoint, nil
}

func newHTTPClient(injected *http.Client) http.Client {
	var client http.Client
	if injected != nil {
		client = *injected
	}
	// Redirects such as 307 would replay the form with its secret and token.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

func (v *Verifier) siteverify(parent context.Context, token, key string) (siteverifyResponse, error) {
	var reply siteverifyResponse
	ctx, cancel := context.WithTimeout(parent, v.timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return reply, fmt.Errorf("turnstile siteverify: %w", err)
	}
	form := url.Values{"secret": {v.secret}, "response": {token}, "idempotency_key": {key}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return reply, errors.New("could not create turnstile siteverify request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := v.client.Do(req)
	if err != nil {
		return reply, safeRequestError(ctx, err, "turnstile siteverify request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return reply, fmt.Errorf("turnstile siteverify returned HTTP %d", resp.StatusCode)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if readErr != nil {
		return reply, safeRequestError(ctx, readErr, "could not read turnstile siteverify response")
	}
	if err := ctx.Err(); err != nil {
		return reply, fmt.Errorf("turnstile siteverify: %w", err)
	}
	if len(body) > maxResponseBytes {
		return reply, errors.New("turnstile siteverify response exceeds the size limit")
	}
	if json.Unmarshal(body, &reply) != nil || reply.Success == nil {
		return siteverifyResponse{}, errors.New("invalid turnstile siteverify response")
	}
	return reply, nil
}

func safeRequestError(ctx context.Context, cause error, message string) error {
	// Transport errors can include request details. Only preserve canonical context errors.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", message, err)
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", message, context.DeadlineExceeded)
	}
	return errors.New(message)
}

func rejectionError(codes []string) error {
	if len(codes) == 0 {
		return errors.New("turnstile siteverify returned no error code")
	}
	for _, code := range codes {
		switch code {
		case "timeout-or-duplicate", "invalid-input-response", "missing-input-response":
			continue
		case "invalid-input-secret", "missing-input-secret":
			return errors.New("turnstile siteverify secret is missing or invalid")
		case "bad-request":
			return errors.New("turnstile siteverify rejected the request format")
		case internalError:
			return errors.New("turnstile siteverify returned an internal error")
		default:
			return errors.New("turnstile siteverify returned an unknown error code")
		}
	}
	return nil
}
