package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/GokhanOfficial/telegramdrive/internal/api"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

func newAdminCmd() *cobra.Command {
	admin := &cobra.Command{Use: "admin", Short: "Manage an existing drive database locally"}
	var configPath, passwordFile string
	reset := &cobra.Command{Use: "reset-password USERNAME", Short: "Reset a drive user's password and revoke sessions", Args: cobra.ExactArgs(1)}
	reset.RunE = func(cmd *cobra.Command, args []string) error {
		if passwordFile == "" {
			return errors.New("--password-file is required")
		}
		cfg, err := config.Load(configPath)
		if err != nil {
			return err
		}
		password, err := readRecoverySecret(passwordFile)
		if err != nil {
			return err
		}
		defer clear(password)
		d, err := db.Open(cmd.Context(), cfg.Database.Driver, cfg.Database.DSN)
		if err != nil {
			return err
		}
		defer d.Close()
		if err := api.ResetPassword(cmd.Context(), d, args[0], strings.TrimSuffix(strings.TrimSuffix(string(password), "\n"), "\r")); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Password reset and existing sessions revoked")
		return nil
	}
	reset.Flags().StringVarP(&configPath, "config", "c", "", "path to a YAML config file")
	reset.Flags().StringVar(&passwordFile, "password-file", "", "file containing the new password")
	admin.AddCommand(reset)
	return admin
}
