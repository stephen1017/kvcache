// Package client is the Go client for kvcache.
//
// Given several endpoints, it shards keys across them with rendezvous
// (highest-random-weight) hashing: every client configured with the same
// endpoint list sends a given key to the same node, and adding or removing a
// node moves only about 1/N of the keys. The hash is deterministic across
// processes and versions; changing it would remap every key.
//
// A cache miss is not an error: Get returns (nil, false, nil). Callers should
// treat the cache as best-effort and fall back to their source of truth.
package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TTLHeader matches the server's per-write TTL header.
const TTLHeader = "Cache-TTL"

// Client talks to one or more kvcache nodes. It is safe for concurrent use.
type Client struct {
	nodes []node
	hc    *http.Client
}

// node is one endpoint with its precomputed hash.
type node struct {
	base string
	hash uint64
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sets the HTTP client. The default has a 2 second timeout.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.hc = hc } }

// New returns a client for the given base URLs, such as
// "http://kvcache-0.kvcache.kvcache.svc:8080". The order does not matter.
func New(endpoints []string, opts ...Option) (*Client, error) {
	if len(endpoints) == 0 {
		return nil, errors.New("kvcache: at least one endpoint is required")
	}
	c := &Client{hc: &http.Client{Timeout: 2 * time.Second}}
	seen := make(map[string]bool, len(endpoints))
	for _, e := range endpoints {
		u, err := url.Parse(e)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("kvcache: invalid endpoint %q", e)
		}
		base := strings.TrimSuffix(u.String(), "/")
		if seen[base] {
			return nil, fmt.Errorf("kvcache: duplicate endpoint %q", e)
		}
		seen[base] = true
		c.nodes = append(c.nodes, node{base: base, hash: fnv1a(base)})
	}
	for _, opt := range opts {
		opt(c)
	}
	return c, nil
}

// Get returns the value for key. A missing or expired key returns (nil, false, nil).
func (c *Client) Get(ctx context.Context, key string) ([]byte, bool, error) {
	resp, err := c.do(ctx, http.MethodGet, key, nil, 0)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		v, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, false, fmt.Errorf("kvcache: read value: %w", err)
		}
		return v, true, nil
	case http.StatusNotFound:
		return nil, false, nil
	default:
		return nil, false, statusError(resp)
	}
}

// Set stores value under key. A ttl <= 0 uses the server's default TTL.
func (c *Client) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	resp, err := c.do(ctx, http.MethodPost, key, value, ttl)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return statusError(resp)
	}
	return nil
}

// Delete removes key and reports whether it existed.
func (c *Client) Delete(ctx context.Context, key string) (bool, error) {
	resp, err := c.do(ctx, http.MethodDelete, key, nil, 0)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, statusError(resp)
	}
}

// Node returns the base URL that owns key. Useful for debugging routing.
func (c *Client) Node(key string) string {
	if len(c.nodes) == 1 {
		return c.nodes[0].base
	}
	kh := fnv1a(key)
	best, bestScore := 0, uint64(0)
	for i, n := range c.nodes {
		if s := mix(n.hash ^ kh); i == 0 || s > bestScore {
			best, bestScore = i, s
		}
	}
	return c.nodes[best].base
}

// do sends one request for key to the node that owns it.
func (c *Client) do(ctx context.Context, method, key string, body []byte, ttl time.Duration) (*http.Response, error) {
	if key == "" {
		return nil, errors.New("kvcache: key must not be empty")
	}
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Node(key)+"/"+url.PathEscape(key), r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	if ttl > 0 {
		req.Header.Set(TTLHeader, ttl.String())
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("kvcache: %s: %w", method, err)
	}
	return resp, nil
}

// statusError turns an unexpected response into an error, including the server's message.
func statusError(resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	return fmt.Errorf("kvcache: %s %s: %s", resp.Request.Method, resp.Status, strings.TrimSpace(string(msg)))
}

// fnv1a is 64-bit FNV-1a. It must never change: clients would disagree on key ownership.
func fnv1a(s string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

// mix is the splitmix64 finalizer; it spreads the combined node/key hash evenly.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}
