package main

import (
	"context"
	"fmt"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

var statusCmd = &cobra.Command{
	Use:   "status <flow-name>",
	Short: "Get flow status from the flow-pipe API",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			status, err := flowpipev1.NewFlowServiceClient(conn).GetFlowStatus(ctx, &flowpipev1.GetFlowStatusRequest{Name: args[0]})
			if err != nil {
				return fmt.Errorf("get flow status: %w", err)
			}
			return writeProto(cmd, status)
		})
	},
}

func init() {
	rootCmd.AddCommand(statusCmd)
}
