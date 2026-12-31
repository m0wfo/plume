package main

import (
	"errors"
	"fmt"
	"net/mail"
	"os"
	"strings"

	"go.yaml.in/yaml/v4"
)

// fileConfig is the YAML file that lists the users. It holds no secrets.
type fileConfig struct {
	OIDC struct {
		Issuer   string `yaml:"issuer"`
		ClientID string `yaml:"client_id"`
	} `yaml:"oidc"`
	Users []user `yaml:"users"`
}

type user struct {
	Email string `yaml:"email"` // in lower case
	// Sub is the user's ID at the identity provider. Without it, the account goes
	// to the first person who signs in with this email.
	Sub string `yaml:"sub"`
}

func readConfig(path string) (fileConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fileConfig{}, err
	}
	cfg, err := parseConfig(data)
	if err != nil {
		return fileConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func parseConfig(data []byte) (fileConfig, error) {
	var cfg fileConfig
	if err := yaml.Load(data, &cfg, yaml.WithKnownFields()); err != nil {
		return fileConfig{}, err
	}
	// Tokens name their issuer without the slash.
	cfg.OIDC.Issuer = strings.TrimSuffix(cfg.OIDC.Issuer, "/")
	if cfg.OIDC.Issuer == "" || cfg.OIDC.ClientID == "" {
		return fileConfig{}, errors.New("oidc.issuer and oidc.client_id are required")
	}
	if len(cfg.Users) == 0 {
		return fileConfig{}, errors.New("there are no users")
	}
	for i := range cfg.Users {
		u := &cfg.Users[i]
		if address, err := mail.ParseAddress(u.Email); err != nil || address.Address != u.Email {
			return fileConfig{}, fmt.Errorf("user %d: %q is not an email address", i+1, u.Email)
		}
		u.Email = strings.ToLower(u.Email)
		for _, other := range cfg.Users[:i] {
			if other.Email == u.Email {
				return fileConfig{}, fmt.Errorf("%s is listed twice", u.Email)
			}
			if other.Sub == u.Sub && u.Sub != "" {
				return fileConfig{}, fmt.Errorf("%s and %s have the same sub", other.Email, u.Email)
			}
		}
	}
	return cfg, nil
}
