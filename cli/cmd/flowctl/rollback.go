package main

import (
	"context"
	"fmt"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

var rollbackVersion uint64

var rollbackCmd = &cobra.Command{
	Use:   "rollback <flow-name>",
	Short: "Rollback a flow to a previous version (see 'flowctl versions')",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if rollbackVersion == 0 {
			return fmt.Errorf("version is required")
		}
		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			flow, err := flowpipev1.NewFlowServiceClient(conn).RollbackFlow(ctx, &flowpipev1.RollbackFlowRequest{
				Name:    args[0],
				Version: rollbackVersion,
			})
			if err != nil {
				return fmt.Errorf("rollback flow: %w", err)
			}
			return writeProto(cmd, flow)
		})
	},
}

func init() {
	rollbackCmd.Flags().Uint64Var(
		&rollbackVersion,
		"version",
		0,
		"flow version to roll back to",
	)

	rootCmd.AddCommand(rollbackCmd)
}
