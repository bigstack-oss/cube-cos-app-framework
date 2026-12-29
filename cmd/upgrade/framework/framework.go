package framework

import (
	"github.com/bigstack-oss/cube-cos-app-framework/internal/configs"
	"github.com/bigstack-oss/cube-cos-app-framework/internal/definition/base"
	"github.com/bigstack-oss/cube-cos-app-framework/internal/framework"
	"github.com/spf13/cobra"
)

var (
	spec = configs.DefaultSpec
)

func NewUpgradeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "framework",
		Short: "Move a framework's cluster up one RKE2 minor release",
		RunE: func(cmd *cobra.Command, args []string) error {
			return upgrade()
		},
	}

	framework.ParseUpgradeFlags(cmd, &spec)
	return cmd
}

func upgrade() error {
	if base.Welcome {
		base.PrintWelcomeMessages()
	}

	h, err := framework.NewHelper(spec)
	if err != nil {
		return err
	}

	return h.UpgradeKubernetes()
}
