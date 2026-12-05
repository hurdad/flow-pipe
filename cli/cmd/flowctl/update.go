package main

import (
	"context"
	"fmt"

	"github.com/hurdad/flow-pipe/cli/internal/loader"
	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/hurdad/flow-pipe/pkg/flow/normalize"
	"github.com/hurdad/flow-pipe/pkg/flow/validate"
	"google.golang.org/grpc"

	"github.com/spf13/cobra"
)

var (
	updateName            string
	updateExpectedVersion uint64
)

var updateCmd = &cobra.Command{
	Use:   "update <flow.yaml>",
	Short: "Update an existing flow on the flow-pipe API (adds a version)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		spec, err := loader.LoadFlowSpec(args[0])
		if err != nil {
			return err
		}

		name := updateName
		if name == "" {
			name = spec.Name
		}
		if name == "" {
			return fmt.Errorf("flow name is required")
		}
		// The API stores the spec under the flow name; validate that.
		spec.Name = name

		spec = normalize.Normalize(spec)
		if err := validate.Validate(spec); err != nil {
			return err
		}

		req := &flowpipev1.UpdateFlowRequest{Name: name, Spec: spec}
		// Optimistic concurrency: only update if the flow is still at the
		// version the caller last saw.
		if cmd.Flags().Changed("expected-version") {
			req.ExpectedVersion = &updateExpectedVersion
		}

		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			flow, err := flowpipev1.NewFlowServiceClient(conn).UpdateFlow(ctx, req)
			if err != nil {
				return fmt.Errorf("update flow: %w", err)
			}
			fmt.Printf("✅ flow %q updated successfully on %s (version %d)\n", name, apiAddr, flow.GetVersion())
			return nil
		})
	},
}

func init() {
	updateCmd.Flags().StringVar(
		&updateName,
		"name",
		"",
		"flow name to update (defaults to the spec name)",
	)

	updateCmd.Flags().Uint64Var(
		&updateExpectedVersion,
		"expected-version",
		0,
		"fail (Aborted) unless this is still the flow's active version",
	)

	rootCmd.AddCommand(updateCmd)
}
