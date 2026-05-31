package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

var rootCmd = &cobra.Command{
	Use:   "cost-api",
	Short: "Plate AI cost ledger and dashboard API",
	Long:  `cost-api is the central ledger for Plate AI usage events and the read-side for the cost dashboard. See ~/.claude/plans/plate-cost-dashboard-transient-cloud.md for the canonical design.`,
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func init() {
	rootCmd.AddCommand(serveCmd)
}
