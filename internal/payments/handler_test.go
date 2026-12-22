package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"testing"
	"time"
)

func TestParseSignature(t *testing.T) {
	tests := []struct {
		name    string
		header  string
		wantErr bool
	}{
		{
			name:   "valid signature",
			header: "t=1730000000,v1=abcdef",
		},
		{
			name:    "missing timestamp",
			header:  "v1=abcdef",
			wantErr: true,
		},
		{
			name:    "missing v1",
			header:  "t=1730000000",
			wantErr: true,
		},
		{
			name:    "invalid timestamp",
			header:  "t=abc,v1=abcdef",
			wantErr: true,
		},
		{
			name:    "malformed component",
			header:  "t=1730000000,v1",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := parseSignature(tt.header)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseSignature() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestVerifySignature(t *testing.T) {
	const secret = "whsec_aiopen_r2_test"

	body := []byte(`{"id":"evt_test","type":"payment.succeeded"}`)
	handler := NewHandler(nil, secret)

	timestamp := time.Now().Unix()
	message := strconv.FormatInt(timestamp, 10) + "." + string(body)

	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(message))
	validSignature := hex.EncodeToString(mac.Sum(nil))

	tests := []struct {
		name      string
		timestamp int64
		signature string
		body      []byte
		want      bool
	}{
		{
			name:      "valid signature",
			timestamp: timestamp,
			signature: validSignature,
			body:      body,
			want:      true,
		},
		{
			name:      "tampered body",
			timestamp: timestamp,
			signature: validSignature,
			body:      []byte(`{"id":"evt_other"}`),
			want:      false,
		},
		{
			name:      "invalid hex",
			timestamp: timestamp,
			signature: "not-hex",
			body:      body,
			want:      false,
		},
		{
			name:      "expired timestamp",
			timestamp: time.Now().Add(-10 * time.Minute).Unix(),
			signature: validSignature,
			body:      body,
			want:      false,
		},
		{
			name:      "future timestamp outside tolerance",
			timestamp: time.Now().Add(10 * time.Minute).Unix(),
			signature: validSignature,
			body:      body,
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := handler.verifySignature(tt.timestamp, tt.signature, tt.body)
			if got != tt.want {
				t.Fatalf("verifySignature() = %v, want %v", got, tt.want)
			}
		})
	}
}
