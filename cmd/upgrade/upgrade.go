package upgrade

import (
	"github.com/bigstack-oss/cube-cos-app-framework/cmd/upgrade/framework"
	"github.com/spf13/cobra"
)

var (
	upgrade = &cobra.Command{
		Use:   "upgrade",
		Short: "Upgrade framework",
	}
)

func init() {
	upgrade.AddCommand(framework.NewUpgradeCmd())
}

func GetCmd() *cobra.Command {
	return upgrade
}
