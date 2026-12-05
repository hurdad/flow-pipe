package main

import (
	"context"
	"fmt"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

var stopCmd = &cobra.Command{
	Use:     "stop <flow-name>",
	Aliases: []string{"remove", "delete"},
	Short:   "Stop (delete) a flow from the flow-pipe API",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			_, err := flowpipev1.NewFlowServiceClient(conn).DeleteFlow(ctx, &flowpipev1.DeleteFlowRequest{Name: name})
			if err != nil {
				return fmt.Errorf("delete flow: %w", err)
			}
			fmt.Printf("✅ flow %q deleted from %s\n", name, apiAddr)
			return nil
		})
	},
}

func init() {
	rootCmd.AddCommand(stopCmd)
}
