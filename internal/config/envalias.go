package config

import (
	"os"
	"strings"
)

const (
	// PublicEnvPrefix is the preferred prefix of every runtime environment variable.
	PublicEnvPrefix = "QUASARANK_"
	// InternalEnvPrefix is the legacy prefix still accepted as a fallback.
	InternalEnvPrefix = "LAB_"
)

func requireLabPrefix(funcName, labName string) string {
	suffix, ok := strings.CutPrefix(labName, InternalEnvPrefix)
	if !ok {
		panic("config." + funcName + ": variable name " + labName + " must start with " + InternalEnvPrefix)
	}
	return PublicEnvPrefix + suffix
}

// LookupEnv returns the value of QUASARANK_<suffix> when it is non-empty, else the value of
// labName when non-empty, together with the name of the variable that supplied it ("" when neither).
// An empty value counts as unset, so QUASARANK_X="" falls through to LAB_X.
// It panics when labName does not start with "LAB_".
func LookupEnv(labName string) (value, name string) {
	publicName := requireLabPrefix("LookupEnv", labName)
	if v := os.Getenv(publicName); v != "" {
		return v, publicName
	}
	if v := os.Getenv(labName); v != "" {
		return v, labName
	}
	return "", ""
}

// LookupProcessEnv inspects the OS process environment via os.LookupEnv so set-but-blank
// variables remain distinguishable from unset ones. Non-empty QUASARANK_<suffix> beats
// LAB_<suffix>; empty QUASARANK_<suffix> falls back to non-empty LAB_<suffix>; when only
// QUASARANK_<suffix> (or LAB_<suffix>) is set to an empty value, it returns ("", varName, true).
// It panics when labName does not start with "LAB_".
func LookupProcessEnv(labName string) (value, name string, set bool) {
	publicName := requireLabPrefix("LookupProcessEnv", labName)
	pubVal, pubOK := os.LookupEnv(publicName)
	labVal, labOK := os.LookupEnv(labName)
	if pubOK && pubVal != "" {
		return pubVal, publicName, true
	}
	if labOK && labVal != "" {
		return labVal, labName, true
	}
	if pubOK {
		return "", publicName, true
	}
	if labOK {
		return "", labName, true
	}
	return "", "", false
}

// LookupDotEnv inspects a parsed .env map with the same alias precedence as LookupProcessEnv.
// It panics when labName does not start with "LAB_".
func LookupDotEnv(m map[string]string, labName string) (value, name string, set bool) {
	publicName := requireLabPrefix("LookupDotEnv", labName)
	if len(m) == 0 {
		return "", "", false
	}
	pubVal, pubOK := m[publicName]
	labVal, labOK := m[labName]
	if pubOK && pubVal != "" {
		return pubVal, publicName, true
	}
	if labOK && labVal != "" {
		return labVal, labName, true
	}
	if pubOK {
		return "", publicName, true
	}
	if labOK {
		return "", labName, true
	}
	return "", "", false
}

// LookupEnvInMap returns the non-empty value of QUASARANK_<suffix> or LAB_<suffix> from m,
// matching LookupEnv semantics for in-memory maps. It panics when labName does not start with "LAB_".
func LookupEnvInMap(m map[string]string, labName string) (value, name string) {
	publicName := requireLabPrefix("LookupEnvInMap", labName)
	if len(m) == 0 {
		return "", ""
	}
	if v := m[publicName]; v != "" {
		return v, publicName
	}
	if v := m[labName]; v != "" {
		return v, labName
	}
	return "", ""
}
