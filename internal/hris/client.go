package hris

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// RemoteError is a {"status":0} reply: a failure the server reported inside
// HTTP 200. It is never treated as an empty result (S3).
type RemoteError struct{ Message string }

func (e *RemoteError) Error() string { return "darwinbox: " + e.Message }

// Client calls the Darwinbox stand-in's employee API.
type Client struct {
	base   string
	apiKey string
	hc     *http.Client
}

// NewClient returns a client for baseURL, the API root (for the stand-in,
// the host followed by /darwinbox).
func NewClient(baseURL, apiKey string, hc *http.Client) *Client {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &Client{base: strings.TrimRight(baseURL, "/"), apiKey: apiKey, hc: hc}
}

// Delta returns records changed strictly after since, oldest change first.
// Each carries the server's UpdatedAt.
func (c *Client) Delta(ctx context.Context, since time.Time) ([]Associate, error) {
	var out []Associate
	err := c.call(ctx, "/api/employees/delta", map[string]string{"updated_since": since.Format(time.RFC3339Nano)}, &out)
	return out, err
}

// Get returns one record by Associate ID.
func (c *Client) Get(ctx context.Context, id string) (Associate, error) {
	var out Associate
	err := c.call(ctx, "/api/employee", map[string]string{"associate_id": id}, &out)
	return out, err
}

func (c *Client) call(ctx context.Context, path string, body, data any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("api_key", c.apiKey)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("darwinbox: %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var env struct {
		Status  *int            `json:"status"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("darwinbox: %s: bad response: %w", path, err)
	}
	if env.Status == nil {
		return fmt.Errorf("darwinbox: %s: response has no status", path)
	}
	if *env.Status != 1 {
		return &RemoteError{Message: env.Message}
	}
	if err := json.Unmarshal(env.Data, data); err != nil {
		return fmt.Errorf("darwinbox: %s: bad data: %w", path, err)
	}
	return nil
}
