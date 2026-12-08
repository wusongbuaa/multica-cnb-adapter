package config

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The adapter keeps everything it owns in one directory, its home: the env
// file with the configuration and state.json with what it has delivered.
const (
	// HomeEnv overrides the home directory. It is read from the process
	// environment only, since it decides where the env file is.
	HomeEnv = "ADAPTER_HOME"
	// DirName is the home directory under the user's home.
	DirName = ".multica-cnb-adapter"
	// EnvFileName is the env file inside the home directory.
	EnvFileName = "env"
)

// EnvTemplate is the commented env file that `init` writes.
//
//go:embed env.example
var EnvTemplate string

// Home returns $ADAPTER_HOME, or ~/.multica-cnb-adapter.
func Home() (string, error) {
	if v := strings.TrimSpace(os.Getenv(HomeEnv)); v != "" {
		return filepath.Abs(v)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot find the user's home directory (%v); set %s", err, HomeEnv)
	}
	return filepath.Join(home, DirName), nil
}

// DefaultEnvFile is the env file in the home directory.
func DefaultEnvFile() (string, error) {
	home, err := Home()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, EnvFileName), nil
}

func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	values, err := ParseEnvFile(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return values, nil
}

// ListenAddr resolves ADAPTER_LISTEN_ADDR the way Load does (process
// environment, then the home env file, then the default) without requiring
// the rest of the configuration to be valid. The health check uses it.
func ListenAddr() string {
	if v := strings.TrimSpace(os.Getenv("ADAPTER_LISTEN_ADDR")); v != "" {
		return v
	}
	if path, err := DefaultEnvFile(); err == nil {
		if values, err := readEnvFile(path); err == nil && strings.TrimSpace(values["ADAPTER_LISTEN_ADDR"]) != "" {
			return strings.TrimSpace(values["ADAPTER_LISTEN_ADDR"])
		}
	}
	return DefaultListenAddr
}

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }
