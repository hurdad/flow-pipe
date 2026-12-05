package main

import (
	"context"
	"fmt"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

var versionsCmd = &cobra.Command{
	Use:   "versions <flow-name>",
	Short: "List a flow's stored versions, newest first (rollback targets)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			resp, err := flowpipev1.NewFlowServiceClient(conn).ListFlowVersions(ctx, &flowpipev1.ListFlowVersionsRequest{Name: args[0]})
			if err != nil {
				return fmt.Errorf("list flow versions: %w", err)
			}
			return writeProto(cmd, resp)
		})
	},
}

func init() {
	rootCmd.AddCommand(versionsCmd)
}
