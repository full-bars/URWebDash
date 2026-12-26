package main

// Secret-file credentials read from mounted files instead of environment
// values: a long-lived API key (URNETWORK_API_KEY_FILE) and a user
// auth/password pair (URNETWORK_USER_AUTH_FILE, URNETWORK_PASSWORD_FILE).
//
// Only file paths come from the environment. Secret values stay in memory,
// are sent only to the coordinator, and never reach the data folder, a log
// line, a URL, a process argument or a child environment. The API key is read
// straight from its file and never copied anywhere.

import (
	"fmt"
	"os"
	"strings"
)

const (
	apiKeyFileEnv = "URNETWORK_API_KEY_FILE"
)

// readAPIKeyFileAt reads and validates the API key in path: surrounding
// whitespace is trimmed and the server's shape (urn_ followed by 52 letters or
// digits) is checked. The error names the variable and path, never the file
// contents.
func readAPIKeyFileAt(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: read %s: %w", apiKeyFileEnv, path, err)
	}
	key := strings.TrimSpace(string(b))
	if !validAPIKey(key) {
		return "", fmt.Errorf("%s: %s does not hold a valid API key (expected urn_ followed by 52 letters or digits)", apiKeyFileEnv, path)
	}
	return key, nil
}

// readAPIKeyFileSecret reads the URNETWORK_API_KEY_FILE credential. set is
// true when the variable is non-empty. A set variable is never ignored: a
// missing, unreadable or malformed file is an error, and the caller must not
// fall back to another credential.
func readAPIKeyFileSecret() (key string, set bool, err error) {
	path := os.Getenv(apiKeyFileEnv)
	if path == "" {
		return "", false, nil
	}
	key, err = readAPIKeyFileAt(path)
	if err != nil {
		return "", true, err
	}
	return key, true, nil
}
