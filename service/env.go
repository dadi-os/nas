package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// requireEnv returns the value of key or an error with CodeConfigMissing semantics.
func requireEnv(key string) (string, error) {
	v := os.Getenv(key)
	if v == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	return v, nil
}

// requireSeconds returns the positive whole number of seconds in key as a duration, or an
// error with CodeConfigMissing semantics.
func requireSeconds(key string) (time.Duration, error) {
	raw, err := requireEnv(key)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be a positive whole number of seconds", key)
	}
	return time.Duration(n) * time.Second, nil
}

// requirePort returns the TCP or UDP port number in key, or an error with CodeConfigMissing
// semantics.
func requirePort(key string) (int, error) {
	raw, err := requireEnv(key)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("%s must be a port from 1 to 65535", key)
	}
	return n, nil
}

// requireList returns the comma separated, non-empty names in key, or an error with
// CodeConfigMissing semantics.
func requireList(key string) ([]string, error) {
	raw, err := requireEnv(key)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s names no value", key)
	}
	return out, nil
}

// defaultChromium is the product's Chromium binary on dadiOS (Fedora's chromium-browser).
const defaultChromium = "chromium-browser"

// chromiumBin is the Chromium to run: CHROMIUM_BIN, an optional override the Compose and dev
// images set to chromium, else defaultChromium.
func chromiumBin() string {
	if bin := strings.TrimSpace(os.Getenv("CHROMIUM_BIN")); bin != "" {
		return bin
	}
	return defaultChromium
}
