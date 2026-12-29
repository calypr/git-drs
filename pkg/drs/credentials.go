package drs

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	applog "github.com/calypr/git-drs/pkg/logger"
	syconf "github.com/calypr/syfon/client/config"
	syrequest "github.com/calypr/syfon/client/request"
	"github.com/golang-jwt/jwt/v5"
)

// EnsureValidCredential validates a Gen3 credential and refreshes an expired
// access token with its API key when possible.
func EnsureValidCredential(ctx context.Context, cred *syconf.Credential, logger *slog.Logger) error {
	if cred == nil {
		return fmt.Errorf("invalid credential: credential is nil")
	}
	if cred.AccessToken != "" && cred.AccessToken == cred.APIKey {
		return fmt.Errorf("invalid credential: access token and API key must differ")
	}

	manager := syconf.NewConfigure(logger)
	accessTokenValid, accessErr := manager.IsTokenValid(cred.AccessToken)
	if accessTokenValid {
		return nil
	}
	apiKeyValid, apiKeyErr := manager.IsTokenValid(cred.APIKey)
	if !apiKeyValid {
		return fmt.Errorf("invalid credential: both access token and API key are invalid: %v; %v", redactCredentialError(accessErr, cred), redactCredentialError(apiKeyErr, cred))
	}

	transport := &syrequest.AuthTransport{
		Base: applog.ObserveHTTPTransport(http.DefaultTransport),
		Cred: cred,
		Mode: syrequest.AuthModeBearer,
	}
	if refreshErr := transport.NewAccessToken(ctx); refreshErr != nil {
		return fmt.Errorf("failed to refresh access token: %v (original error: %v)", redactCredentialError(refreshErr, cred), redactCredentialError(accessErr, cred))
	}
	saveRefreshedCredential(manager, cred, logger)
	return nil
}

func redactCredentialError(err error, cred *syconf.Credential) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	if cred != nil {
		for _, secret := range []string{cred.AccessToken, cred.APIKey} {
			if secret = strings.TrimSpace(secret); secret != "" {
				message = strings.ReplaceAll(message, secret, "[REDACTED]")
			}
		}
	}
	return fmt.Errorf("%s", message)
}

func saveRefreshedCredential(manager *syconf.Manager, cred *syconf.Credential, logger *slog.Logger) {
	if err := manager.Save(cred); err != nil && logger != nil {
		logger.Warn("failed to save refreshed token", "error", err)
	}
}

func ParseAPIEndpointFromToken(tokenString string) (string, error) {
	claims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(tokenString, &claims)
	if err != nil {
		return "", fmt.Errorf("failed to decode token in ParseAPIEndpointFromToken: %w", err)
	}
	issURL, ok := claims["iss"].(string)
	if !ok {
		return "", fmt.Errorf("missing or invalid 'iss' claim")
	}
	parsedURL, err := url.Parse(issURL)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s://%s", parsedURL.Scheme, parsedURL.Host), nil
}
