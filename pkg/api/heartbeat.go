package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/log"
)

// HeartbeatMaxAge is the age beyond which a heartbeat in a bulk request the
// API rejected as a whole is considered permanently rejected. It matches
// Wakapi's default heartbeat_max_age.
const HeartbeatMaxAge = 168 * time.Hour

// SendHeartbeats sends a bulk of heartbeats to the wakatime api and returns the result.
// The API does not guarantuee the setting of the Heartbeat property of the result.
// On certain errors, like 429/too many heartbeats, this is omitted and not set.
//
// ErrRequest is returned upon request failure with no received response from api.
// ErrAuth is returned upon receiving a 401 Unauthorized api response.
// Err is returned on any other api response related error.
func (c *Client) SendHeartbeats(ctx context.Context, heartbeats []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
	logger := log.Extract(ctx)

	logger.Debugf("sending %d heartbeat(s) to api", len(heartbeats))

	var (
		results  []heartbeat.Result
		firstErr error
	)

	grouped := groupByAPIURLAndKey(heartbeats)
	keys := sortKeys(grouped)

	for _, k := range keys {
		hh := grouped[k]

		// Determine the URL to use, if heartbeat has APIURL set then use it. Otherwise use client's baseURL.
		baseURL := c.baseURL
		if hh[0].APIURL != "" {
			baseURL = hh[0].APIURL
		}

		url := baseURL + "/users/current/heartbeats.bulk"

		logger.Debugf("sending %d heartbeat(s) to %s", len(hh), url)

		res, err := c.sendHeartbeats(ctx, url, hh)
		if err != nil {
			// Report every heartbeat of this destination as failed and carry on,
			// so destinations are delivered and retried independently.
			logger.Debugf("failed sending %d heartbeat(s) to %s: %s", len(hh), url, err)

			results = append(results, failedResults(ctx, url, hh, err)...)

			if firstErr == nil {
				firstErr = err
			}

			continue
		}

		for i := range res {
			if i >= len(hh) {
				break
			}

			res[i].Heartbeat = hh[i]
		}

		results = append(results, res...)
	}

	return results, firstErr
}

// failedResults reports every heartbeat of a failed request as undelivered,
// so it is retried. The exception is a plain 400 for the whole request: the
// server rejected the batch itself, and Wakapi does so when every heartbeat
// in it is older than its max age. Heartbeats older than HeartbeatMaxAge get
// status 400 there, so they are not requeued and cannot block the offline
// queue forever. Newer heartbeats are still retried, because the 400 may
// have another cause; once they expire, they are dropped too.
func failedResults(ctx context.Context, url string, hh []heartbeat.Heartbeat, err error) []heartbeat.Result {
	var (
		results  = make([]heartbeat.Result, 0, len(hh))
		expired  int
		errBadRq ErrBadRequest
	)

	badRequest := errors.As(err, &errBadRq)
	cutoff := float64(time.Now().Add(-HeartbeatMaxAge).Unix())

	for _, h := range hh {
		result := heartbeat.Result{Errors: []string{err.Error()}, Heartbeat: h}

		if badRequest && h.Time < cutoff {
			result.Status = http.StatusBadRequest
			expired++
		}

		results = append(results, result)
	}

	if expired > 0 {
		log.Extract(ctx).Warnf(
			"dropping %d heartbeat(s) older than %s after a bad request response from %q, they will not be retried",
			expired,
			HeartbeatMaxAge,
			url,
		)
	}

	return results
}

func (c *Client) sendHeartbeats(ctx context.Context, url string, hh []heartbeat.Heartbeat) ([]heartbeat.Result, error) {
	logger := log.Extract(ctx)

	data, err := json.Marshal(hh)
	if err != nil {
		return nil, fmt.Errorf("failed to json encode body: %s", err)
	}

	logger.Debugf("heartbeats: %s", string(data))

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewBuffer(data))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %s", err)
	}

	req.Header.Set("Content-Type", "application/json")

	// set auth header here for every request due to multiple api key support
	setAuthHeader(req, hh[0].APIKey)

	resp, err := c.Do(ctx, req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, ErrTimeout{Err: fmt.Errorf("request to %q timed out", url)}
		}

		return nil, Err{Err: fmt.Errorf("failed making request to %q: %s", url, err)}
	}
	defer resp.Body.Close() // nolint:errcheck,gosec,gosec

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, Err{Err: fmt.Errorf("failed reading response body from %q: %s", url, err)}
	}

	switch resp.StatusCode {
	case http.StatusCreated, http.StatusAccepted:
	case http.StatusUnauthorized:
		return nil, ErrAuth{Err: fmt.Errorf("authentication failed at %q", url)}
	case http.StatusBadRequest:
		return nil, ErrBadRequest{Err: fmt.Errorf("bad request at %q", url)}
	default:
		return nil, Err{Err: fmt.Errorf(
			"invalid response status from %q. got: %d, want: %d/%d. body: %q",
			url,
			resp.StatusCode,
			http.StatusCreated,
			http.StatusAccepted,
			string(body),
		)}
	}

	results, err := ParseHeartbeatResponses(ctx, body)
	if err != nil {
		return nil, Err{Err: fmt.Errorf("failed parsing results from %q: %s", url, err)}
	}

	return results, nil
}

// ParseHeartbeatResponses parses the aggregated responses returned by the heartbeat bulk endpoint.
func ParseHeartbeatResponses(ctx context.Context, data []byte) ([]heartbeat.Result, error) {
	var responsesBody struct {
		Responses [][]json.RawMessage `json:"responses"`
	}

	err := json.Unmarshal(data, &responsesBody)
	if err != nil {
		return nil, fmt.Errorf("failed to parse json response body: %s. body: %q", err, string(data))
	}

	var results []heartbeat.Result

	for n, r := range responsesBody.Responses {
		result, err := parseHeartbeatResponse(ctx, r)
		if err != nil {
			return nil, fmt.Errorf("failed parsing result #%d: %s. body: %q", n, err, string(data))
		}

		results = append(results, result)
	}

	return results, nil
}

// parseHeartbeatResponse parses one response of the aggregated responses returned by the heartbeat bulk endpoint.
func parseHeartbeatResponse(ctx context.Context, data []json.RawMessage) (heartbeat.Result, error) {
	var result heartbeat.Result

	type responseData struct {
		ID string `json:"id"`
	}

	type responseBody struct {
		Data responseData `json:"data"`
	}

	err := json.Unmarshal(data[1], &result.Status)
	if err != nil {
		return heartbeat.Result{}, fmt.Errorf("failed to parse json status: %s", err)
	}

	if result.Status < http.StatusOK || result.Status > 299 {
		resultErrors, err := parseHeartbeatResponseError(ctx, data[0])
		if err != nil {
			return heartbeat.Result{}, fmt.Errorf("failed to parse result errors: %s", err)
		}

		result.Errors = resultErrors

		return heartbeat.Result{
			Errors: result.Errors,
			Status: result.Status,
		}, nil
	}

	var responseBodyData responseBody

	err = json.Unmarshal(data[0], &responseBodyData)
	if err != nil {
		return heartbeat.Result{}, fmt.Errorf("failed to parse json heartbeat: %s", err)
	}

	result.ID = responseBodyData.Data.ID

	return result, nil
}

// parseHeartbeatResponseError parses one error of the aggregated responses returned by the heartbeat bulk endpoint.
func parseHeartbeatResponseError(ctx context.Context, data json.RawMessage) ([]string, error) {
	logger := log.Extract(ctx)

	var errs []string

	type responseBodyErr struct {
		Error  *string         `json:"error"`
		Errors *map[string]any `json:"errors"`
	}

	// 1. try "error" key
	var resultError string

	err := json.Unmarshal(data, &responseBodyErr{Error: &resultError})
	if err != nil {
		logger.Debugf("failed to parse json heartbeat error or 'error' key not found: %s", err)
	}

	if resultError != "" {
		errs = append(errs, resultError)
		return errs, nil
	}

	// 2. try "errors" key
	var resultErrors map[string]any

	err = json.Unmarshal(data, &responseBodyErr{Errors: &resultErrors})
	if err != nil {
		logger.Debugf("failed to parse json heartbeat errors or 'errors' key not found: %s", err)
	}

	if resultErrors == nil {
		return nil, errors.New("failed to detect any errors despite invalid response status")
	}

	for field, messages := range resultErrors {
		// skipping parsing dependencies errors as it won't happen because we are
		// filtering in the cli.
		if field == "dependencies" {
			continue
		}

		m := make([]string, len(messages.([]any)))
		for i, v := range messages.([]any) {
			m[i] = fmt.Sprint(v)
		}

		errs = append(errs, fmt.Sprintf(
			"%s: %s",
			field,
			strings.Join(m, " "),
		))
	}

	return errs, nil
}

func groupByAPIURLAndKey(hh []heartbeat.Heartbeat) map[string][]heartbeat.Heartbeat {
	var grouped = make(map[string][]heartbeat.Heartbeat, 0)

	for _, h := range hh {
		// Group by combination of APIURL and APIKey
		key := h.APIURL + "|" + h.APIKey
		grouped[key] = append(grouped[key], h)
	}

	return grouped
}

func sortKeys[K string, V any](m map[K]V) []K {
	keys := make([]K, len(m))
	i := 0

	for k := range m {
		keys[i] = k
		i++
	}

	slices.Sort(keys)

	return keys
}

func setAuthHeader(req *http.Request, apiKey string) {
	authHeaderValue, _ := BasicAuth{Secret: apiKey}.HeaderValue()

	req.Header.Set("Authorization", authHeaderValue)
}
