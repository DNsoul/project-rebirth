// Package redatlas asks Red Atlas (atlas.redline.ac), a public monitor of
// which hosting addresses can be reached from Russia, about one address.
//
// Two things are used. A live check: Red Atlas has a few Globalping probes in
// Russia and its own point in Frankfurt open a TCP or TLS connection to the
// address right now. And what it knows of the address's /24 from its own
// rounds: whether connections from Russian networks are cut after the first
// 16 KB, which a ping or a handshake cannot show.
//
// No key is needed. The public limits are 6 live checks in 10 minutes and 120
// requests a minute per source address; a live check of the same address
// within 10 minutes returns the earlier result.
package redatlas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

const api = "https://atlas.redline.ac/api/v1"

// PollInterval is how often a running live check is looked at.
const PollInterval = 2 * time.Second

// ErrLimit means the live-check allowance for this address is used up.
var ErrLimit = errors.New("red atlas: the live-check allowance is used up")

// Client talks to the Red Atlas API.
type Client struct {
	base string
	http *http.Client
	poll time.Duration
}

// New returns a client.
func New() *Client {
	return &Client{base: api, http: &http.Client{Timeout: 20 * time.Second}, poll: PollInterval}
}

// NewAt returns a client that talks to another address, such as a stub, and
// looks at a running check as often as poll says.
func NewAt(base string, poll time.Duration) *Client {
	c := New()
	c.base, c.poll = strings.TrimSuffix(base, "/"), poll
	return c
}

// Point is one place a live check ran from.
type Point struct {
	City    string  `json:"city"`
	Network string  `json:"net"`
	ASN     int     `json:"asn"`
	OK      bool    `json:"ok"`
	RTT     float64 `json:"rtt"`
}

// Check is the outcome of a live check.
type Check struct {
	Target string `json:"target"`

	// Status is Red Atlas's own verdict: open, blocked, partial or down;
	// StatusText and Reason say it in Russian.
	Status     string `json:"status"`
	StatusText string `json:"status_text"`
	Reason     string `json:"reason_text"`

	// Port and Proto are what was tried: tcp, tls or ssh.
	Port  int    `json:"port"`
	Proto string `json:"proto"`

	// RU are the points in Russia, Control the ones abroad.
	RU      []Point `json:"ru"`
	Control []Point `json:"ctrl"`

	Registry Registry `json:"registry"`

	// Cached says the answer is an earlier check of the same address.
	Cached bool `json:"-"`
}

// Registry is what the cheburcheck.ru registry says of the address.
type Registry struct {
	Blocked bool `json:"blocked"`

	// Whitelist is null when the address is on no whitelist; what it holds
	// otherwise is not documented, so it is kept as it came.
	Whitelist json.RawMessage `json:"whitelist"`
}

// Whitelisted reports whether the registry lists the address on a whitelist.
func (r Registry) Whitelisted() bool {
	w := strings.TrimSpace(string(r.Whitelist))
	return w != "" && w != "null" && w != "false" && w != "[]" && w != "{}" && w != `""`
}

// LiveCheck checks the address now and waits for the answer.
func (c *Client) LiveCheck(ctx context.Context, ip string) (Check, error) {
	var started struct {
		ID     string `json:"id"`
		Cached bool   `json:"cached"`
	}
	if err := c.do(ctx, http.MethodPost, "/check", map[string]string{"target": ip}, &started); err != nil {
		return Check{}, err
	}
	if started.ID == "" {
		return Check{}, errors.New("red atlas: the check was not started")
	}
	for {
		var st struct {
			Status string `json:"status"`
			Error  string `json:"error"`
			Result *Check `json:"result"`
		}
		if err := c.do(ctx, http.MethodGet, "/check/"+started.ID, nil, &st); err != nil {
			return Check{}, err
		}
		switch st.Status {
		case "done":
			if st.Result == nil {
				return Check{}, errors.New("red atlas: the check came back empty")
			}
			st.Result.Cached = started.Cached
			return *st.Result, nil
		case "error":
			return Check{}, fmt.Errorf("red atlas: the check failed: %s", firstLine(st.Error))
		}
		select {
		case <-ctx.Done():
			return Check{}, ctx.Err()
		case <-time.After(c.poll):
		}
	}
}

// Cut is what Red Atlas has seen of the "16 KB" cut on an address's /24:
// connections from some Russian networks die after the first few kilobytes.
type Cut struct {
	Seen bool `json:"has_cut"`

	// Text says in Russian which networks were tried and what came out.
	Red  string `json:"red"`
	Calm string `json:"calm"`

	Tested int `json:"tested"`
}

// Words says it in one line.
func (c Cut) Words() string {
	if c.Seen && c.Red != "" {
		return c.Red
	}
	return c.Calm
}

// Subnet is what Red Atlas knows of a /24 from its own rounds.
type Subnet struct {
	Net        string `json:"net"`
	Hoster     string `json:"hoster_name"`
	Status     string `json:"status"`
	StatusText string `json:"status_text"`
	LastCheck  int64  `json:"last_check"`
	Cut        *Cut   `json:"cut"`
}

// SubnetOf returns what Red Atlas knows of the /24 the address is in. A subnet
// it does not watch comes back with an empty Status.
func (c *Client) SubnetOf(ctx context.Context, ip string) (Subnet, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() {
		return Subnet{}, fmt.Errorf("red atlas: %q is not an IPv4 address", ip)
	}
	b := addr.As4()
	net := fmt.Sprintf("%d.%d.%d.0", b[0], b[1], b[2])
	var s Subnet
	err = c.do(ctx, http.MethodGet, "/subnets/"+net, nil, &s)
	var nf notFound
	if errors.As(err, &nf) {
		return Subnet{Net: net}, nil
	}
	return s, err
}

type notFound struct{ path string }

func (e notFound) Error() string { return "red atlas: nothing at " + e.path }

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return ErrLimit
	case resp.StatusCode == http.StatusNotFound:
		return notFound{path}
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &e)
		msg := e.Message
		if msg == "" {
			msg = e.Error
		}
		if msg == "" {
			msg = firstLine(string(raw))
		}
		return fmt.Errorf("red atlas %s %s: %s: %s", method, path, resp.Status, msg)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("red atlas: the answer is not valid JSON: %w", err)
	}
	return nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}
