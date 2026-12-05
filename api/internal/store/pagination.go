package store

import (
	"encoding/base64"
	"errors"
	"strings"
)

// Page token kinds, so a token from one list RPC is rejected by another.
const (
	flowTokenKind   = "f"
	schemaTokenKind = "s"
)

// encodePageToken returns an opaque token for "continue after last". It is
// not a security boundary: decoded values are validated like any input.
func encodePageToken(kind, last string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(kind + ":" + last))
}

// decodePageToken reverses encodePageToken for the given kind.
func decodePageToken(token, kind string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", err
	}
	last, ok := strings.CutPrefix(string(raw), kind+":")
	if !ok || last == "" {
		return "", errors.New("page token kind mismatch")
	}
	return last, nil
}
