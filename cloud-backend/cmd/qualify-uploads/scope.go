package main

import (
	"errors"
	"strings"
)

const QualificationPrefixRoot = "qualification/r1"

var ErrQualificationScope = errors.New("object key outside qualification run namespace")
var ErrInvalidKey = errors.New("invalid qualification key")

// Namespace checks retained from PR #68. The runner also requires an exact allowlisted key.
// ValidateQualificationRunID checks that runID is a safe, non-empty identifier segment.
func ValidateQualificationRunID(runID string) error {
	if runID == "" || len(runID) > 64 {
		return ErrQualificationScope
	}
	for i := 0; i < len(runID); i++ {
		c := runID[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' && c != '_' {
			return ErrQualificationScope
		}
	}
	return nil
}

// ValidateQualificationKey enforces strict isolation to qualification/r1/<runID>/...
func ValidateQualificationKey(runID, key string) error {
	if err := ValidateQualificationRunID(runID); err != nil {
		return err
	}
	if key == "" || strings.HasPrefix(key, "/") || strings.HasSuffix(key, "/") {
		return ErrInvalidKey
	}
	if strings.ContainsAny(key, "\\?#\x00\r\n") {
		return ErrInvalidKey
	}
	parts := strings.Split(key, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return ErrInvalidKey
		}
	}
	expectedPrefix := QualificationPrefixRoot + "/" + runID + "/"
	if !strings.HasPrefix(key, expectedPrefix) || len(key) <= len(expectedPrefix) {
		return ErrQualificationScope
	}
	return nil
}
