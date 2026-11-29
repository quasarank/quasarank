package config

import (
	"os"
	"strings"
)

// PublicEnvPrefix is the canonical prefix of every runtime environment variable.
const PublicEnvPrefix = "QUASARANK_"

func requireQuasarankPrefix(funcName, key string) {
	if !strings.HasPrefix(key, PublicEnvPrefix) {
		panic("config." + funcName + ": variable name " + key + " must start with " + PublicEnvPrefix)
	}
}

// LookupEnv returns the value of key from the process environment ("" when unset or empty).
// It panics unless key starts with PublicEnvPrefix.
func LookupEnv(key string) string {
	requireQuasarankPrefix("LookupEnv", key)
	return os.Getenv(key)
}

// LookupProcessEnv inspects the OS process environment via os.LookupEnv so set-but-empty
// variables remain distinguishable from unset ones.
// It panics unless key starts with PublicEnvPrefix.
func LookupProcessEnv(key string) (value string, set bool) {
	requireQuasarankPrefix("LookupProcessEnv", key)
	return os.LookupEnv(key)
}

// LookupDotEnv inspects a parsed .env map, distinguishing set-but-empty keys from absent ones.
// It panics unless key starts with PublicEnvPrefix.
func LookupDotEnv(m map[string]string, key string) (value string, set bool) {
	requireQuasarankPrefix("LookupDotEnv", key)
	if len(m) == 0 {
		return "", false
	}
	v, ok := m[key]
	return v, ok
}

// LookupEnvInMap returns the value of key from m ("" when m is empty or key is absent).
// It panics unless key starts with PublicEnvPrefix.
func LookupEnvInMap(m map[string]string, key string) string {
	requireQuasarankPrefix("LookupEnvInMap", key)
	if len(m) == 0 {
		return ""
	}
	return m[key]
}
