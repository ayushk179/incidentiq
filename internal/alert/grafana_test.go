package alert

import (
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestVerify(t *testing.T) {
	t.Parallel()
	secret := []byte("s3cret")
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"status":"firing"}`)
	ts := strconv.FormatInt(now.Unix(), 10)
	good := Sign(secret, ts, body)

	v := Verifier{Secret: secret, MaxSkew: 5 * time.Minute, Now: func() time.Time { return now }}
	tests := []struct {
		name    string
		v       Verifier
		body    []byte
		ts, sig string
		want    error // nil: valid
	}{
		{name: "valid", v: v, body: body, ts: ts, sig: good},
		{name: "valid, millisecond timestamp", v: v, body: body,
			ts: strconv.FormatInt(now.UnixMilli(), 10), sig: Sign(secret, strconv.FormatInt(now.UnixMilli(), 10), body)},
		{name: "valid, uppercase hex", v: v, body: body, ts: ts, sig: upper(good)},
		{name: "body changed", v: v, body: []byte(`{"status":"resolved"}`), ts: ts, sig: good, want: ErrBadSignature},
		{name: "timestamp changed (signature covers it)", v: v, body: body,
			ts: strconv.FormatInt(now.Unix()-1, 10), sig: good, want: ErrBadSignature},
		{name: "wrong secret", v: v, body: body, ts: ts, sig: Sign([]byte("other"), ts, body), want: ErrBadSignature},
		{name: "not hex", v: v, body: body, ts: ts, sig: "zz", want: ErrBadSignature},
		{name: "replayed after the window", v: v, body: body,
			ts: strconv.FormatInt(now.Add(-6*time.Minute).Unix(), 10), sig: Sign(secret, strconv.FormatInt(now.Add(-6*time.Minute).Unix(), 10), body),
			want: ErrStaleTimestamp},
		{name: "from the future", v: v, body: body,
			ts: strconv.FormatInt(now.Add(6*time.Minute).Unix(), 10), sig: Sign(secret, strconv.FormatInt(now.Add(6*time.Minute).Unix(), 10), body),
			want: ErrStaleTimestamp},
		{name: "no timestamp", v: v, body: body, ts: "", sig: good, want: ErrMissingSignature},
		{name: "no signature", v: v, body: body, ts: ts, sig: "", want: ErrMissingSignature},
		{name: "timestamp not a number", v: v, body: body, ts: "yesterday", sig: good, want: ErrStaleTimestamp},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.v.Verify(tt.body, tt.ts, tt.sig)
			if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("Verify = %v, want %v", err, tt.want)
			}
		})
	}

	if err := (Verifier{MaxSkew: time.Minute}).Verify(body, ts, good); err == nil {
		t.Error("a verifier without a secret accepted a request")
	}
}

func upper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'f' {
			b[i] = c - 'a' + 'A'
		}
	}
	return string(b)
}
