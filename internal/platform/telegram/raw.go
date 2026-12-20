package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

type Me struct {
	ID                         int64           `json:"id"`
	Username                   string          `json:"username"`
	SupportsJoinRequestQueries bool            `json:"supports_join_request_queries"`
	Raw                        json.RawMessage `json:"-"`
}

// GetMe requires a nonzero ID and returns the original result object in Raw. A missing capability field is false.
func (c *Client) GetMe(ctx context.Context) (Me, error) {
	raw, err := c.callJSON(ctx, "getMe", struct{}{})
	if err != nil {
		return Me{}, err
	}
	var me *Me
	if err := json.Unmarshal(raw, &me); err != nil {
		return Me{}, fmt.Errorf("decode telegram getMe result: %w", redactError(err, c.token))
	}
	if me == nil {
		return Me{}, errors.New("telegram getMe result must be a JSON object")
	}
	if me.ID == 0 {
		return Me{}, errors.New("telegram getMe result must have a nonzero id")
	}
	me.Raw = raw
	return *me, nil
}

// Update has only its ID when DecodeErr is set. The error never contains the payload.
type Update struct {
	models.Update
	DecodeErr error
}

// GetUpdates omits allowed_updates when allowed is nil. An unreadable update_id rejects the batch.
func (c *Client) GetUpdates(ctx context.Context, offset int64, limit int, timeout time.Duration, allowed []string) ([]Update, error) {
	if limit < 1 || limit > 100 {
		return nil, errors.New("telegram getUpdates limit must be between 1 and 100")
	}
	params := struct {
		Offset         int64     `json:"offset"`
		Limit          int       `json:"limit"`
		Timeout        int64     `json:"timeout"`
		AllowedUpdates *[]string `json:"allowed_updates,omitempty"`
	}{Offset: offset, Limit: limit, Timeout: int64(max(0, timeout/time.Second))}
	if allowed != nil {
		params.AllowedUpdates = &allowed
	}
	result, err := c.callJSON(ctx, "getUpdates", params)
	if err != nil {
		return nil, err
	}
	raw, err := readUpdateBatch(result, limit)
	if err != nil {
		return nil, fmt.Errorf("decode telegram getUpdates result: %w", redactError(err, c.token))
	}
	updates := make([]Update, 0, len(raw))
	for _, entry := range raw {
		update, err := c.decodeUpdate(entry)
		if err != nil {
			return nil, err
		}
		updates = append(updates, update)
	}
	return updates, nil
}

func readUpdateBatch(result json.RawMessage, limit int) ([]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(result))
	start, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if start != json.Delim('[') {
		return nil, errors.New("telegram getUpdates result must be an array")
	}
	// The byte cap alone cannot bound the number of decoded elements.
	batch := make([]json.RawMessage, 0, limit)
	for decoder.More() {
		if len(batch) == limit {
			return nil, fmt.Errorf("telegram getUpdates response exceeds requested limit %d", limit)
		}
		var entry json.RawMessage
		if err := decoder.Decode(&entry); err != nil {
			return nil, err
		}
		batch = append(batch, entry)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	return batch, nil
}

func (c *Client) decodeUpdate(raw json.RawMessage) (Update, error) {
	var update Update
	decodeErr := json.Unmarshal(raw, &update.Update)
	if decodeErr == nil && update.ID != 0 {
		return update, nil
	}
	var header struct {
		ID *int64 `json:"update_id"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return Update{}, fmt.Errorf("decode telegram update_id: %w", redactError(err, c.token))
	}
	if header.ID == nil {
		return Update{}, errors.New("telegram update has no update_id")
	}
	if decodeErr == nil {
		return update, nil
	}
	return Update{Update: models.Update{ID: *header.ID}, DecodeErr: payloadFreeError(raw, decodeErr)}, nil
}

// payloadFreeError names the update type and field, because the original error may quote values from the payload.
func payloadFreeError(raw json.RawMessage, err error) error {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields) // The caller has already read the update ID from this object.
	delete(fields, "update_id")
	kind := strings.Join(slices.Sorted(maps.Keys(fields)), ", ")
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return fmt.Errorf("telegram update (%s) does not fit its model: field %q is not %s", kind, typeErr.Field, typeErr.Type)
	}
	return fmt.Errorf("telegram update (%s) does not fit its model: %T", kind, err)
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
		MigrateTo  int `json:"migrate_to_chat_id"`
	} `json:"parameters"`
}

func (c *Client) callJSON(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode telegram %s request: %w", method, redactError(err, c.token))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.serverURL+"/bot"+c.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create telegram %s request: %w", method, redactError(err, c.token))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send telegram %s request: %w", method, redactError(err, c.token))
	}
	body, err = readBody(resp)
	if err != nil {
		return nil, fmt.Errorf("read telegram %s response: %w", method, withHTTPStatusError(method, resp, err))
	}
	envelope, err := c.decodeAPIResponse(method, resp, body)
	if err != nil {
		return nil, err
	}
	if !envelope.OK {
		return nil, envelope.apiError(method, envelope.retryAfter(resp), c.token)
	}
	return envelope.Result, nil
}

func (c *Client) decodeAPIResponse(method string, resp *http.Response, body []byte) (apiResponse, error) {
	var envelope apiResponse
	decodeErr := json.Unmarshal(body, &envelope)
	status := resp.StatusCode
	if status >= 400 && status < 600 && (decodeErr != nil || envelope.OK || envelope.ErrorCode == 0) {
		return apiResponse{}, httpStatusError(method, resp)
	}
	if decodeErr != nil {
		return apiResponse{}, fmt.Errorf("decode telegram %s response: %w", method, redactError(decodeErr, c.token))
	}
	return envelope, nil
}

func readBody(resp *http.Response) (body []byte, err error) {
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			body = nil
			err = errors.Join(err, closeErr)
		}
	}()
	body, err = io.ReadAll(limitResponseBody(resp))
	if err != nil {
		return nil, err
	}
	return body, nil
}

func (r apiResponse) retryAfter(resp *http.Response) int {
	if r.ErrorCode != http.StatusTooManyRequests {
		return 0
	}
	if seconds := r.Parameters.RetryAfter; seconds > 0 {
		return seconds
	}
	return retryAfterSeconds(resp.Header.Get("Retry-After"))
}

func (r apiResponse) apiError(method string, seconds int, token string) error {
	description := r.Description
	if token != "" {
		description = tokenReplacer(token).Replace(description)
	}
	switch r.ErrorCode {
	case http.StatusBadRequest:
		// Upstream only recognizes migration parameters on HTTP 400.
		if r.Parameters.MigrateTo != 0 {
			return &bot.MigrateError{
				Message:         fmt.Sprintf("%s: %s", bot.ErrorBadRequest, description),
				MigrateToChatID: r.Parameters.MigrateTo,
			}
		}
		return fmt.Errorf("%w, %s", bot.ErrorBadRequest, description)
	case http.StatusUnauthorized:
		return fmt.Errorf("%w, %s", bot.ErrorUnauthorized, description)
	case http.StatusForbidden:
		return fmt.Errorf("%w, %s", bot.ErrorForbidden, description)
	case http.StatusNotFound:
		return fmt.Errorf("%w, %s", bot.ErrorNotFound, description)
	case http.StatusConflict:
		return fmt.Errorf("%w, %s", bot.ErrorConflict, description)
	case http.StatusTooManyRequests:
		return &bot.TooManyRequestsError{
			Message:    fmt.Sprintf("%s, %s", bot.ErrorTooManyRequests, description),
			RetryAfter: seconds,
		}
	default:
		return ordinaryAPIError(method, r.ErrorCode, description)
	}
}

func ordinaryAPIError(method string, code int, description string) error {
	return fmt.Errorf("%s%s, %d %s", apiErrorPrefix, method, code, description)
}

func httpStatusError(method string, resp *http.Response) error {
	status := resp.StatusCode
	fallback := apiResponse{ErrorCode: status, Description: http.StatusText(status)}
	return fallback.apiError(method, fallback.retryAfter(resp), "")
}

func withHTTPStatusError(method string, resp *http.Response, err error) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return err
	}
	return errors.Join(httpStatusError(method, resp), err)
}

func retryAfterSeconds(value string) int {
	seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, strconv.IntSize-1)
	if err != nil {
		return 1
	}
	return int(seconds)
}
