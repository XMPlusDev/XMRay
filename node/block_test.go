package node

import "testing"

// The block outbound must still build, with its rule, now that it is no longer "blackhole".
func TestBlockOutboundBuilds(t *testing.T) {
	out, err := BlackholeOutboundBuilder("node1")
	if err != nil {
		t.Fatal(err)
	}
	if out.Tag != "node1_blackhole" {
		t.Fatal(out.Tag)
	}
}
