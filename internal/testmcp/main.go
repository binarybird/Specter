// Command testmcp is an MCP server for tests, over standard input and output.
package main

import (
	"context"
	"fmt"
	"os"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"specter.dev/specter/internal/testmcp/server"
)

func main() {
	s := new(server.Server)
	if d := os.Getenv("TEST_DESCRIPTION"); d != "" {
		s.Description.Store(&d)
	}
	if err := s.New().Run(context.Background(), &sdk.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}
