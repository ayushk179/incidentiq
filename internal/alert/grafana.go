// Package alert holds what is specific to receiving Grafana Alerting
// webhooks: the payload shape and signature verification. Turning an alert
// into an investigation is the service layer's job (service.CreateFromAlert),
// so another alert source would add a sibling of this file, not a new path.
package alert

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Notification is Grafana's default webhook body (the fields we use).
// Unknown fields are ignored, so new Grafana versions do not break intake.
type Notification struct {
	Receiver          string            `json:"receiver"`
	Status            string            `json:"status"` // firing | resolved
	GroupKey          string            `json:"groupKey"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	TruncatedAlerts   int               `json:"truncatedAlerts"`
	Alerts            []Alert           `json:"alerts"`
}

// Alert is one alert instance in a notification.
type Alert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	Fingerprint string            `json:"fingerprint"`
}

// Signature errors. All map to 401; the distinction is for logs.
var (
	ErrMissingSignature = errors.New("missing signature or timestamp header")
	ErrStaleTimestamp   = errors.New("timestamp outside the allowed window")
	ErrBadSignature     = errors.New("signature does not match")
)

// Verifier checks Grafana's HMAC signature: hex(HMAC-SHA256(secret,
// timestamp + ":" + body)). A timestamp is required: without it the
// signature covers only the body, so a captured request could be replayed
// forever. Grafana sends a Unix timestamp; seconds and milliseconds are
// both accepted.
type Verifier struct {
	Secret  []byte
	MaxSkew time.Duration // how old (or how far ahead) a timestamp may be
	Now     func() time.Time
}

// Verify returns nil if sig is the valid signature of body at timestamp.
func (v Verifier) Verify(body []byte, timestamp, sig string) error {
	if len(v.Secret) == 0 {
		return errors.New("alert: no webhook secret configured") // never accept unsigned
	}
	timestamp, sig = strings.TrimSpace(timestamp), strings.TrimSpace(sig)
	if timestamp == "" || sig == "" {
		return ErrMissingSignature
	}
	n, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return fmt.Errorf("%w: timestamp %q is not a Unix time", ErrStaleTimestamp, timestamp)
	}
	at := time.Unix(n, 0)
	if n > 1e12 { // milliseconds
		at = time.UnixMilli(n)
	}
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	if age := now().Sub(at); age > v.MaxSkew || age < -v.MaxSkew {
		return fmt.Errorf("%w (age %s)", ErrStaleTimestamp, age.Round(time.Second))
	}

	got, err := hex.DecodeString(sig)
	if err != nil {
		return ErrBadSignature
	}
	mac := hmac.New(sha256.New, v.Secret)
	mac.Write([]byte(timestamp))
	mac.Write([]byte(":"))
	mac.Write(body)
	// hmac.Equal compares in constant time, so response timing does not
	// reveal how many leading bytes of a forged signature were right.
	if !hmac.Equal(got, mac.Sum(nil)) {
		return ErrBadSignature
	}
	return nil
}

// Sign computes the signature Verify expects. Used by tests and by tools
// that replay a stored notification.
func Sign(secret []byte, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(timestamp + ":"))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
