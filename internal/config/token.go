package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// TokenFile is where UniLB keeps the admin token it made itself, inside
// the data folder.
const TokenFile = "admin-token"

// needsToken reports whether the admin port can be reached from other
// machines while nobody set a token.
func (c *Config) needsToken() bool {
	return !IsLoopback(c.Admin.Listen) && c.Admin.Token == "" && !c.Admin.Insecure
}

// SavedToken reads the token UniLB made earlier ("" = none yet).
func SavedToken(dataDir string) (string, error) {
	path := filepath.Join(dataDir, TokenFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if len(token) < minToken {
		return "", fmt.Errorf("%s is damaged: delete it and restart to get a new token", path)
	}
	return token, nil
}

// ensureToken returns the saved token, making one the first time. It is
// 192 random bits, in a file only its owner can read.
func ensureToken(dataDir string) (string, error) {
	if token, err := SavedToken(dataDir); err != nil || token != "" {
		return token, err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	raw := make([]byte, 24)
	_, _ = rand.Read(raw) // never fails (see crypto/rand)
	token := hex.EncodeToString(raw)
	path := filepath.Join(dataDir, TokenFile)
	// O_EXCL: if another UniLB made one just now, use that one.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return SavedToken(dataDir)
	}
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(token + "\n")
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path) // don't leave half a token behind
		return "", err
	}
	return token, nil
}
