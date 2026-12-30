package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

func getEnvOrDefault(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

func getEnvIntOrDefault(key string, defaultVal int) int {
	if val := os.Getenv(key); val != "" {
		var result int
		// On parse failure, return defaultVal rather than the zero value
		// — silently zeroing a port/limit on a typo was a real footgun.
		if _, err := fmt.Sscanf(val, "%d", &result); err != nil {
			return defaultVal
		}
		return result
	}
	return defaultVal
}

func getEnvFloatOrDefault(key string, defaultVal float64) float64 {
	if val := os.Getenv(key); val != "" {
		var result float64
		if _, err := fmt.Sscanf(val, "%f", &result); err != nil {
			return defaultVal
		}
		return result
	}
	return defaultVal
}

func getDurationOrDefault(key string, defaultVal time.Duration) time.Duration {
	if val := os.Getenv(key); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			return d
		}
	}
	return defaultVal
}

func coalesceDuration(envRaw string, cfgVal time.Duration, defaultVal time.Duration) time.Duration {
	if strings.TrimSpace(envRaw) != "" {
		if d, err := time.ParseDuration(envRaw); err == nil {
			return d
		}
	}
	if cfgVal > 0 {
		return cfgVal
	}
	return defaultVal
}

// coalesce returns the first non-empty string.
func coalesce(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
