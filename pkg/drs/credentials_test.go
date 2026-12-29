package drs

import (
	"context"
	"errors"
	"strings"
	"testing"

	syconf "github.com/calypr/syfon/client/config"
)

func TestEnsureValidCredentialRejectsReusedAPIKey(t *testing.T) {
	t.Parallel()

	err := EnsureValidCredential(context.Background(), &syconf.Credential{
		AccessToken: "same-secret",
		APIKey:      "same-secret",
	}, nil)
	if err == nil {
		t.Fatal("expected reused API key to be rejected")
	}
	if !strings.Contains(err.Error(), "access token and API key must differ") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRedactCredentialErrorRemovesSecrets(t *testing.T) {
	cred := &syconf.Credential{AccessToken: "access-secret", APIKey: "api-secret"}
	err := redactCredentialError(errors.New("request failed with access-secret and api-secret"), cred)
	if strings.Contains(err.Error(), cred.AccessToken) || strings.Contains(err.Error(), cred.APIKey) {
		t.Fatalf("credential error leaked secret: %v", err)
	}
}

func TestParseAPIEndpointFromToken(t *testing.T) {
	tokenString := "eyJhbGciOiJIUzI1NiJ9.eyJpc3MiOiJodHRwczovL2NvbW1vbnMuZXhhbXBsZS5vcmcvIn0.c2ln"

	endpoint, err := ParseAPIEndpointFromToken(tokenString)
	if err != nil {
		t.Fatalf("ParseAPIEndpointFromToken error: %v", err)
	}
	if endpoint != "https://commons.example.org" {
		t.Fatalf("endpoint = %q, want https://commons.example.org", endpoint)
	}
}

func TestParseAPIEndpointFromTokenErrors(t *testing.T) {
	secretMarker := "token-secret-marker"
	tests := []string{
		"invalid-token",
		"eyJhbGciOiJIUzI1NiJ9.e30.signature",
		secretMarker,
	}
	for _, tokenString := range tests {
		if _, err := ParseAPIEndpointFromToken(tokenString); err == nil {
			t.Fatalf("expected error for token %q", tokenString)
		} else if strings.Contains(err.Error(), secretMarker) {
			t.Fatalf("token was included in parse error: %v", err)
		}
	}
}
