package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/GokhanOfficial/telegramdrive/internal/api"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
)

func newAdminCmd() *cobra.Command {
	admin := &cobra.Command{Use: "admin", Short: "Manage an existing drive database locally"}
	var configPath string
	link := &cobra.Command{
		Use:   "link-user USERNAME IDENTITY_ID",
		Short: "Let a Kratos identity sign in as an existing drive user, and enable that user",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			d, err := db.Open(cmd.Context(), cfg.Database.Driver, cfg.Database.DSN)
			if err != nil {
				return err
			}
			defer d.Close()
			previous, err := api.LinkUser(cmd.Context(), d, args[0], args[1])
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "User %q now signs in with identity %s\n", args[0], args[1])
			if previous != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "User %q used this identity before and can no longer sign in\n", previous)
			}
			return nil
		},
	}
	link.Flags().StringVarP(&configPath, "config", "c", "", "path to a YAML config file")
	admin.AddCommand(link)
	return admin
}
