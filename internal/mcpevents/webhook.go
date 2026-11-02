// Package mcpevents implements the ChatGPT webhook subset of MCP Events.
package mcpevents

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

func signingKey(secret string) ([]byte, error) {
	raw, ok := strings.CutPrefix(secret, "whsec_")
	if !ok {
		return nil, errors.New("invalid signing secret")
	}
	if strings.ContainsAny(raw, "\r\n\t ") {
		return nil, errors.New("invalid signing secret")
	}
	b, e := base64.StdEncoding.DecodeString(raw)
	if e != nil {
		b, e = base64.RawStdEncoding.DecodeString(raw)
	}
	if e != nil || len(b) < 24 || len(b) > 64 {
		return nil, errors.New("invalid signing secret")
	}
	return b, nil
}
func signature(secret, id, ts string, body []byte) string {
	key, _ := signingKey(secret)
	h := hmac.New(sha256.New, key)
	h.Write([]byte(id + "." + ts + "."))
	h.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(h.Sum(nil))
}

var blocked = []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3", "::/96", "::ffff:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7", "fe80::/10", "ff00::/8"}

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, s := range blocked {
		if netip.MustParsePrefix(s).Contains(ip) {
			return false
		}
	}
	return true
}
func callbackURL(raw string) error {
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || len(raw) > 4096 {
		return errors.New("unsafe callback URL")
	}
	if ip, e := netip.ParseAddr(u.Hostname()); e == nil && !publicIP(ip) {
		return errors.New("unsafe callback address")
	}
	return nil
}
func webhookClient() *http.Client {
	tr := &http.Transport{TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 10 * time.Second, DisableKeepAlives: true}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, e := net.SplitHostPort(address)
		if e != nil {
			return nil, e
		}
		ips, e := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if e != nil || len(ips) == 0 {
			return nil, errors.New("callback DNS failed")
		}
		for _, ip := range ips {
			if !publicIP(ip) {
				return nil, errors.New("unsafe callback address")
			}
		}
		var last error
		for _, ip := range ips {
			conn, e := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if e == nil {
				return conn, nil
			}
			last = e
		}
		return nil, last
	}
	return &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("callback redirect blocked") }}
}
func (s *Service) post(ctx context.Context, sub subscription, id string, body []byte) (int, []byte, error) {
	if len(body) > 262144 {
		return 413, nil, errors.New("payload too large")
	}
	if e := callbackURL(sub.URL); e != nil {
		return 0, nil, e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", sub.URL, bytes.NewReader(body))
	if e != nil {
		return 0, nil, e
	}
	ts := fmt.Sprint(time.Now().Unix())
	sig := signature(sub.Secret, id, ts, body)
	if sub.OldSecret != "" && sub.RotateUntil > time.Now().Unix() {
		sig += " " + signature(sub.OldSecret, id, ts, body)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", ts)
	req.Header.Set("webhook-signature", sig)
	req.Header.Set("X-MCP-Subscription-Id", sub.ID)
	resp, e := s.client.Do(req)
	if e != nil {
		return 0, nil, e
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if e != nil || len(b) > 8192 {
		return resp.StatusCode, nil, errors.New("invalid callback response")
	}
	return resp.StatusCode, b, nil
}
func (s *Service) verify(ctx context.Context, sub subscription) error {
	cacheKey := hash(sub.Owner + "\x00" + sub.URL + "\x00" + sub.Secret)
	if s.verified[cacheKey] > time.Now().Unix() {
		return nil
	}
	challenge := newID("challenge_")
	b, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	code, body, e := s.post(ctx, sub, newID("verification_"), b)
	if e != nil {
		reason := "connection_failed"
		var ne net.Error
		if errors.As(e, &ne) && ne.Timeout() {
			reason = "timeout"
		}
		var dns *net.DNSError
		if errors.As(e, &dns) {
			reason = "dns_error"
		}
		return rpcError(-32015, "Callback verification failed", reason)
	}
	var out struct {
		Challenge string `json:"challenge"`
	}
	if code < 200 || code >= 300 || json.Unmarshal(body, &out) != nil || subtle.ConstantTimeCompare([]byte(out.Challenge), []byte(challenge)) != 1 {
		return rpcError(-32015, "Callback verification failed", "challenge_failed")
	}
	if len(s.verified) > 1024 {
		s.verified = map[string]int64{}
	}
	s.verified[cacheKey] = time.Now().Add(5 * time.Minute).Unix()
	return nil
}
