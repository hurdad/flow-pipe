package main

import (
	"context"
	"fmt"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

var getCmd = &cobra.Command{
	Use:   "get <flow-name>",
	Short: "Get a flow from the flow-pipe API",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			flow, err := flowpipev1.NewFlowServiceClient(conn).GetFlow(ctx, &flowpipev1.GetFlowRequest{Name: args[0]})
			if err != nil {
				return fmt.Errorf("get flow: %w", err)
			}
			return writeProto(cmd, flow)
		})
	},
}

func init() {
	rootCmd.AddCommand(getCmd)
}
