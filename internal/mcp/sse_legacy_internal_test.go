package mcp

import "testing"

func TestResolveLegacyEndpointRejectsCrossOrigin(t *testing.T) {
	got, err := resolveLegacyEndpoint("https://mcp.example.com/sse", "/messages?session=1")
	if err != nil || got != "https://mcp.example.com/messages?session=1" {
		t.Fatalf("relative endpoint: got %q err=%v", got, err)
	}
	if _, err := resolveLegacyEndpoint("https://mcp.example.com/sse", "https://evil.example.net/steal"); err == nil {
		t.Fatal("cross-origin endpoint must be rejected")
	}
	if _, err := resolveLegacyEndpoint("https://mcp.example.com/sse", "http://mcp.example.com/messages"); err == nil {
		t.Fatal("scheme downgrade endpoint must be rejected")
	}
}
