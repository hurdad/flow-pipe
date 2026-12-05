package main

import (
	"context"
	"fmt"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

// maxListPages bounds pagination so a server that keeps returning tokens
// cannot loop the CLI forever.
const maxListPages = 10000

var listCmd = &cobra.Command{
	Use:   "list",
	Short: "List flows from the flow-pipe API",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			client := flowpipev1.NewFlowServiceClient(conn)

			// The API returns flows a page at a time; fetch every page and
			// print them as one response.
			all := &flowpipev1.ListFlowsResponse{}
			token := ""
			for page := 0; ; page++ {
				if page == maxListPages {
					return fmt.Errorf("list flows: more than %d pages", maxListPages)
				}
				resp, err := client.ListFlows(ctx, &flowpipev1.ListFlowsRequest{PageToken: token})
				if err != nil {
					return fmt.Errorf("list flows: %w", err)
				}
				all.Flows = append(all.Flows, resp.GetFlows()...)
				if resp.GetNextPageToken() == "" {
					break
				}
				if resp.GetNextPageToken() == token {
					return fmt.Errorf("list flows: server repeated page token")
				}
				token = resp.GetNextPageToken()
			}
			return writeProto(cmd, all)
		})
	},
}

func init() {
	rootCmd.AddCommand(listCmd)
}
