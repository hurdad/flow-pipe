package main

import (
	"context"
	"fmt"

	"github.com/hurdad/flow-pipe/cli/internal/loader"
	"github.com/hurdad/flow-pipe/pkg/flow/normalize"
	"github.com/hurdad/flow-pipe/pkg/flow/validate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"

	"github.com/spf13/cobra"
)

var submitCmd = &cobra.Command{
	Use:   "submit <flow.yaml>",
	Short: "Create a new flow on the flow-pipe API (use 'update' for an existing flow)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		// 1. Load YAML → FlowSpec
		spec, err := loader.LoadFlowSpec(args[0])
		if err != nil {
			return err
		}

		// 2. Normalize + validate locally
		spec = normalize.Normalize(spec)
		if err := validate.Validate(spec); err != nil {
			return err
		}

		// 3. Create the flow
		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			_, err := flowpipev1.NewFlowServiceClient(conn).CreateFlow(ctx, &flowpipev1.CreateFlowRequest{
				Spec: spec,
			})
			if status.Code(err) == codes.AlreadyExists {
				return fmt.Errorf("submit flow: %w (use 'flowctl update' to change an existing flow)", err)
			}
			if err != nil {
				return fmt.Errorf("submit flow: %w", err)
			}

			fmt.Printf("✅ flow %q submitted successfully to %s\n", spec.Name, apiAddr)
			return nil
		})
	},
}

func init() {
	rootCmd.AddCommand(submitCmd)
}
