package limiter

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

const (
	presenceEmail = testTag + "_user@x"
	presenceAddr  = "192.0.2.1"
)

func open(t *testing.T, info *InboundInfo, ip string, limit int) func() {
	t.Helper()
	release, rejected := admit(info, presenceEmail, 7, ip, limit, testTag)
	if rejected {
		t.Fatalf("connection from %s rejected", ip)
	}
	return release
}

// An address leaves Redis when its last connection closes, and not before.
func TestPresenceRemovedWithLastConnection(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	first := open(t, info, presenceAddr, 0)
	second := open(t, info, presenceAddr, 0)

	first()
	first() // a repeated release must not count twice
	if n := len(hkeys(t, mr, ipKey("user@x"))); n != 1 {
		t.Fatalf("%d fields with a connection still open, want 1", n)
	}
	second()
	if got := hkeys(t, mr, ipKey("user@x")); len(got) != 0 {
		t.Errorf("fields = %v after the last close, want none", got)
	}
	live := info.GlobalIPLimit.live
	if len(live.online(testTag)) != 0 || len(live.entries) != 0 {
		t.Error("the closed address is still tracked")
	}
}

// Closing frees the limit slot straight away.
func TestPresenceCloseFreesSlot(t *testing.T) {
	info, _ := newTestLimiter(t, testTag)
	release := open(t, info, presenceAddr, 1)
	if !checkLimit(info, presenceEmail, 7, "192.0.2.2", 1, testTag) {
		t.Fatal("a second address was admitted at a limit of 1")
	}
	release()
	open(t, info, "192.0.2.2", 1)
}

// A rejected address must be neither reported nor renewed: renewing would write
// it without checking the limit.
func TestPresenceRejectedIsForgotten(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	open(t, info, presenceAddr, 1)
	checkLimit(info, presenceEmail, 7, "192.0.2.2", 1, testTag)

	live := info.GlobalIPLimit.live
	live.renew()
	if got := hkeys(t, mr, ipKey("user@x")); !slices.Equal(got, []string{ipField(presenceAddr, testTag)}) {
		t.Errorf("fields = %v, want only the admitted address", got)
	}
	if n := len(live.online(testTag)); n != 1 {
		t.Errorf("%d addresses online, want 1", n)
	}
}

// Without renewal, as after a crash, a field expires.
func TestPresenceExpiresWithoutHeartbeat(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	open(t, info, presenceAddr, 0)
	mr.FastForward(presenceTTL + time.Second)
	if got := hkeys(t, mr, ipKey("user@x")); len(got) != 0 {
		t.Errorf("fields = %v, want them expired", got)
	}
}

// The heartbeat keeps an idle connection's address alive and restores it if
// Redis loses it.
func TestPresenceHeartbeat(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	open(t, info, presenceAddr, 0)
	live := info.GlobalIPLimit.live

	for range 10 {
		mr.FastForward(presenceHeartbeat)
		live.renew()
	}
	if n := len(hkeys(t, mr, ipKey("user@x"))); n != 1 {
		t.Fatalf("%d fields after %v of heartbeats, want 1", n, 10*presenceHeartbeat)
	}
	mr.FlushAll()
	live.renew()
	if n := len(hkeys(t, mr, ipKey("user@x"))); n != 1 {
		t.Errorf("%d fields after Redis lost its data, want 1", n)
	}
}

// Each field expires by itself: activity from another address must not keep a
// dead one alive.
func TestPresenceFieldsExpireSeparately(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	// Recorded directly, as by a node that has since crashed.
	dead := ipField("192.0.2.9", "node_b")
	other, otherRedis := newPresence(info.GlobalIPLimit.client, time.Second), mr
	other.connect(ipKey("user@x"), "node_b", "node_b_user@x", "192.0.2.9", 7, 0)

	open(t, info, presenceAddr, 0)
	for range 4 {
		otherRedis.FastForward(presenceHeartbeat)
		info.GlobalIPLimit.live.renew()
	}
	if got := hkeys(t, mr, ipKey("user@x")); slices.Contains(got, dead) || len(got) != 1 {
		t.Errorf("fields = %v, want the dead node's field gone and ours kept", got)
	}
}

// A longer expiry set on the hash by another node must survive.
func TestPresenceDoesNotShortenHashExpiry(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	key := ipKey("user@x")
	mr.HSet(key, "192.0.2.9|node_b", "7")
	mr.SetTTL(key, time.Hour)
	open(t, info, presenceAddr, 0)
	if ttl := mr.TTL(key); ttl != time.Hour {
		t.Errorf("hash TTL = %v, want 1h", ttl)
	}
}

// A shutdown removes this node's addresses only.
func TestPresenceCloseRemovesOwnEntries(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	release := open(t, info, presenceAddr, 0)
	mr.HSet(ipKey("user@x"), "192.0.2.9|node_b", "7")

	info.GlobalIPLimit.live.close()
	release() // connections closing after shutdown are harmless
	if got := hkeys(t, mr, ipKey("user@x")); !slices.Equal(got, []string{"192.0.2.9|node_b"}) {
		t.Errorf("fields = %v, want only the other node's", got)
	}
}

// Connections closing while others from the same address open must never
// remove a field that is still in use, or leave one behind.
func TestPresenceReconnectRace(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	live := info.GlobalIPLimit.live

	for round := range 100 {
		old := open(t, info, presenceAddr, 1)
		var current func()
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); old() }()
		go func() { defer wg.Done(); live.renew() }()
		go func() {
			defer wg.Done()
			current, _ = admit(info, presenceEmail, 7, presenceAddr, 1, testTag)
		}()
		wg.Wait()

		if n := len(hkeys(t, mr, ipKey("user@x"))); n != 1 || len(live.online(testTag)) != 1 {
			t.Fatalf("round %d: the open connection's address is missing", round)
		}
		current()
		if got := hkeys(t, mr, ipKey("user@x")); len(got) != 0 {
			t.Fatalf("round %d: stale fields %v", round, got)
		}
	}
}

// Many short connections across a few addresses leave nothing behind.
func TestPresenceChurnLeavesNothing(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if release, rejected := admit(info, presenceEmail, 7, fmt.Sprintf("192.0.2.%d", i%5), 0, testTag); !rejected {
				release()
			}
		}()
	}
	wg.Wait()
	if got := hkeys(t, mr, ipKey("user@x")); len(got) != 0 {
		t.Errorf("fields left behind: %v", got)
	}
	if n := len(info.GlobalIPLimit.live.entries); n != 0 {
		t.Errorf("%d entries left in memory", n)
	}
}
