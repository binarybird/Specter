// Command testmcp is an MCP server for tests, over standard input and output.
package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"specter.dev/specter/internal/testmcp/server"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "-complain" { // shows a secret and ends
		fmt.Fprint(os.Stderr, strings.Repeat(os.Getenv(os.Args[2]), 1000))
		os.Exit(1)
	}
	s := new(server.Server)
	if d := os.Getenv("TEST_DESCRIPTION"); d != "" {
		s.Description.Store(&d)
	}
	if err := s.New().Run(context.Background(), &sdk.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}
