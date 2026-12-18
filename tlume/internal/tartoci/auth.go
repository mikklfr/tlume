package tartoci

import (
	"os"

	"github.com/google/go-containerregistry/pkg/authn"
)

const (
	EnvRegistryUsername = "TART_REGISTRY_USERNAME"
	EnvRegistryPassword = "TART_REGISTRY_PASSWORD"
)

// envKeychain authenticates against any OCI registry using Tart's standard
// environment variables when both are set.
type envKeychain struct{}

func (envKeychain) Resolve(_ authn.Resource) (authn.Authenticator, error) {
	user := os.Getenv(EnvRegistryUsername)
	pass := os.Getenv(EnvRegistryPassword)
	if user != "" && pass != "" {
		return &authn.Basic{
			Username: user,
			Password: pass,
		}, nil
	}
	return authn.Anonymous, nil
}

// DefaultKeychain resolves credentials from TART_REGISTRY_USERNAME /
// TART_REGISTRY_PASSWORD first, then falls back to Docker's credential chain
// (~/.docker/config.json and credential helpers), and finally anonymous auth
// for public registries such as GHCR.
func DefaultKeychain() authn.Keychain {
	return authn.NewMultiKeychain(envKeychain{}, authn.DefaultKeychain)
}
