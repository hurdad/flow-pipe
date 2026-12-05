package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	flowpipev1 "github.com/hurdad/flow-pipe/gen/go/flowpipe/v1"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

var schemaCmd = &cobra.Command{
	Use:   "schema",
	Short: "Manage schema registry entries",
}

var (
	schemaCreateFormat   string
	schemaCreateFilePath string
)

var schemaCreateCmd = &cobra.Command{
	Use:   "create <schema-id>",
	Short: "Create a new schema version",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		format, err := parseQueueSchemaFormat(schemaCreateFormat)
		if err != nil {
			return err
		}

		payload, err := readSchemaPayload(schemaCreateFilePath)
		if err != nil {
			return err
		}

		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			resp, err := flowpipev1.NewSchemaRegistryServiceClient(conn).CreateSchema(ctx, &flowpipev1.CreateSchemaRequest{
				Schema: &flowpipev1.SchemaDefinition{
					SchemaId:  args[0],
					Format:    format,
					RawSchema: payload,
				},
			})
			if err != nil {
				return fmt.Errorf("create schema: %w", err)
			}
			return writeProto(cmd, resp)
		})
	},
}

var schemaGetCmd = &cobra.Command{
	Use:   "get <schema-id> <version>",
	Short: "Get a schema version",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		version, err := parseSchemaVersion(args[1])
		if err != nil {
			return err
		}

		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			resp, err := flowpipev1.NewSchemaRegistryServiceClient(conn).GetSchema(ctx, &flowpipev1.GetSchemaRequest{
				SchemaId: args[0],
				Version:  version,
			})
			if err != nil {
				return fmt.Errorf("get schema: %w", err)
			}
			return writeProto(cmd, resp)
		})
	},
}

var schemaListCmd = &cobra.Command{
	Use:   "list <schema-id>",
	Short: "List schema versions",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			client := flowpipev1.NewSchemaRegistryServiceClient(conn)

			// Fetch every page and print them as one response.
			all := &flowpipev1.ListSchemaVersionsResponse{}
			token := ""
			for page := 0; ; page++ {
				if page == maxListPages {
					return fmt.Errorf("list schema versions: more than %d pages", maxListPages)
				}
				resp, err := client.ListSchemaVersions(ctx, &flowpipev1.ListSchemaVersionsRequest{
					SchemaId:  args[0],
					PageToken: token,
				})
				if err != nil {
					return fmt.Errorf("list schema versions: %w", err)
				}
				all.Schemas = append(all.Schemas, resp.GetSchemas()...)
				if resp.GetNextPageToken() == "" {
					break
				}
				if resp.GetNextPageToken() == token {
					return fmt.Errorf("list schema versions: server repeated page token")
				}
				token = resp.GetNextPageToken()
			}
			return writeProto(cmd, all)
		})
	},
}

var schemaDeleteCmd = &cobra.Command{
	Use:   "delete <schema-id>",
	Short: "Delete all schema versions (refused while a flow uses the schema)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return withClient(func(ctx context.Context, conn *grpc.ClientConn) error {
			resp, err := flowpipev1.NewSchemaRegistryServiceClient(conn).DeleteSchema(ctx, &flowpipev1.DeleteSchemaRequest{
				SchemaId: args[0],
			})
			if err != nil {
				return fmt.Errorf("delete schema: %w", err)
			}
			return writeProto(cmd, resp)
		})
	},
}

func parseQueueSchemaFormat(value string) (flowpipev1.InMemorySchemaFormat, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "arrow", "apache-arrow":
		return flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_ARROW, nil
	case "json":
		return flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_JSON, nil
	case "protobuf", "proto":
		return flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_PROTOBUF, nil
	case "flatbuffers", "flatbuffer":
		return flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_FLATBUFFERS, nil
	default:
		return flowpipev1.InMemorySchemaFormat_IN_MEMORY_SCHEMA_FORMAT_UNSPECIFIED, fmt.Errorf(
			"unsupported schema format %q (use arrow, json, protobuf, flatbuffers)",
			value,
		)
	}
}

func parseSchemaVersion(value string) (uint32, error) {
	version, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid schema version %q", value)
	}
	if version == 0 {
		return 0, fmt.Errorf("schema version must be greater than 0")
	}
	return uint32(version), nil
}

func readSchemaPayload(path string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("schema file path is required")
	}
	if path == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return nil, fmt.Errorf("read schema from stdin: %w", err)
		}
		return data, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read schema file %s: %w", path, err)
	}
	return data, nil
}

func init() {
	schemaCreateCmd.Flags().StringVar(
		&schemaCreateFormat,
		"format",
		"",
		"schema format (arrow, json, protobuf, flatbuffers)",
	)

	schemaCreateCmd.Flags().StringVar(
		&schemaCreateFilePath,
		"schema-file",
		"",
		"path to schema file (use - for stdin)",
	)

	if err := schemaCreateCmd.MarkFlagRequired("format"); err != nil {
		panic(err)
	}

	if err := schemaCreateCmd.MarkFlagRequired("schema-file"); err != nil {
		panic(err)
	}

	schemaCmd.AddCommand(schemaCreateCmd)
	schemaCmd.AddCommand(schemaGetCmd)
	schemaCmd.AddCommand(schemaListCmd)
	schemaCmd.AddCommand(schemaDeleteCmd)
	rootCmd.AddCommand(schemaCmd)
}
