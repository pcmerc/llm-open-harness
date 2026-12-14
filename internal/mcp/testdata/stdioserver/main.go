// Command stdioserver is a minimal MCP stdio server used by the Docker
// integration test. It reports the identity and isolation it observes.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	s := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "1"}, nil)
	s.AddTool(&mcp.Tool{Name: "probe", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			_, werr := os.Create("/probe-write")
			_, nerr := net.DialTimeout("tcp", "1.1.1.1:443", 2*time.Second)
			text := fmt.Sprintf("uid=%d token=%q rootfs_writable=%v network=%v",
				os.Getuid(), os.Getenv("TOKEN"), werr == nil, nerr == nil)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
		})
	if err := s.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		os.Exit(1)
	}
}
