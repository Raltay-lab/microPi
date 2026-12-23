package toolsearch

import "testing"

// Pi 1.1.0 (probed through RPC get_messages, system message toolsAdded) declares the tool_search parameters in TypeBox's key order: type, required, properties, and type before description.
// µPi: tightens limit to integer with minimum 1.
func TestInputSchemaKeepsTypeBoxKeyOrder(t *testing.T) {
	const want = `{"type":"object","required":["query"],"properties":{"query":{"type":"string","description":"Search query for unloaded deferred and codemode tools."},"limit":{"type":"integer","minimum":1,"description":"Maximum number of tools to return (positive integer; defaults to 8)."}}}`
	if string(inputSchema) != want {
		t.Fatalf("inputSchema = %s\nwant        %s", inputSchema, want)
	}
}
