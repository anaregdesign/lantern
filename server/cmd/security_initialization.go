package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/server/cmd/commandenv"
	"github.com/anaregdesign/lantern/server/provider"
)

// Initialization runs on the actual target after explicit trust provisioning.
// Normal startup only resumes the selected node's intact CLEAN custody.
func initializeSecurity(ctx context.Context, args []string) error {
	if len(args) > 1 || len(args) == 1 && args[0] != "--data-author" {
		return errors.New("init-security accepts only the optional --data-author flag")
	}
	config, err := provider.LoadSecurityConfig(commandenv.Capture())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	initialize := provider.InitializeSecurity
	if len(args) == 1 {
		initialize = provider.InitializeSecurityWithDataAuthor
	}
	if _, err := initialize(ctx, config); err != nil {
		return fmt.Errorf("initialize security: %w", err)
	}
	return nil
}
