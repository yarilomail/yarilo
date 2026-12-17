package main

import (
	"errors"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"

	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"
)

// A submission process that starts without an auth service would accept
// connections it can authenticate nothing on (#1733).
func TestSubmissionRefusesToStartWithoutAnAuthService(t *testing.T) {
	_, err := dialAuthService("", nil, authrelay.OptionsFrom(config.Defaults().AuthClient))
	if !errors.Is(err, authrelay.ErrNoAuthService) {
		t.Fatalf("an empty auth_service_addr gave %v, want ErrNoAuthService", err)
	}
}
