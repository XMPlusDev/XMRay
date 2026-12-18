package limiter

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

const (
	wifiAddr   = "192.0.2.10" // the PC, and the phone once it is back on wifi
	mobileAddr = "198.51.100.7"
	thirdAddr  = "203.0.113.5"
)

func entryOf(t *testing.T, info *InboundInfo, ip string) *presenceEntry {
	t.Helper()
	live := info.GlobalIPLimit.live
	live.mu.Lock()
	defer live.mu.Unlock()
	e := live.entries[presenceID{ipKey("user@x"), ipField(ip, testTag)}]
	if e == nil {
		t.Fatalf("%s is not tracked", ip)
	}
	return e
}

// goQuiet makes an address look as if its connections moved no traffic for an hour.
func goQuiet(t *testing.T, info *InboundInfo, ip string) {
	t.Helper()
	entryOf(t, info, ip).lastActive.Store(time.Now().Add(-time.Hour).UnixNano())
}

func watchOf(t *testing.T, info *InboundInfo, ip string) func() error {
	t.Helper()
	touch := info.GlobalIPLimit.live.watch(ipKey("user@x"), testTag, ip)
	if touch == nil {
		t.Fatalf("no activity function for %s", ip)
	}
	return touch
}

func fieldsOf(t *testing.T, info *InboundInfo, mr interface {
	HKeys(string) ([]string, error)
}) []string {
	t.Helper()
	got, _ := mr.HKeys(ipKey("user@x"))
	slices.Sort(got)
	return got
}

// A phone that leaves mobile data for wifi leaves its old connection open on the node, with no
// traffic. Its address stops counting after the idle time, so a third device is not turned away
// for a device that is no longer there.
func TestAnAddressThatLeftStopsCounting(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	live := info.GlobalIPLimit.live

	open(t, info, wifiAddr, 2)   // the PC
	open(t, info, mobileAddr, 2) // the phone, on mobile data; this connection is never used again
	if !checkLimit(info, presenceEmail, 7, thirdAddr, 2, testTag) {
		t.Fatal("a third address was admitted at a limit of 2")
	}

	// the phone is on wifi now: the PC keeps moving traffic, the old mobile connection does not
	watchOf(t, info, wifiAddr)()
	goQuiet(t, info, mobileAddr)
	live.sweepIdle()

	want := []string{ipField(wifiAddr, testTag)}
	if got := fieldsOf(t, info, mr); !slices.Equal(got, want) {
		t.Errorf("Redis fields = %v, want only the wifi address", got)
	}
	online := live.online(testTag)
	if len(online) != 1 || online[0].IP != wifiAddr {
		t.Errorf("online = %v, want only the wifi address", online)
	}
	open(t, info, thirdAddr, 2) // its place is free now
}

// An address that keeps moving traffic is never dropped, however long its connection has been open.
func TestAnActiveAddressStays(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	live := info.GlobalIPLimit.live

	open(t, info, wifiAddr, 2)
	touch := watchOf(t, info, wifiAddr)
	goQuiet(t, info, wifiAddr)
	if err := touch(); err != nil { // traffic arrives before the sweep
		t.Fatal(err)
	}
	live.sweepIdle()

	if got := fieldsOf(t, info, mr); len(got) != 1 || len(live.online(testTag)) != 1 {
		t.Errorf("an active address was dropped: fields %v, online %v", got, live.online(testTag))
	}
}

// Traffic after the address was dropped checks it back in: with room it counts again...
func TestAnIdleAddressComesBackWithRoom(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	live := info.GlobalIPLimit.live

	open(t, info, mobileAddr, 2)
	touch := watchOf(t, info, mobileAddr)
	goQuiet(t, info, mobileAddr)
	live.sweepIdle()
	if len(live.online(testTag)) != 0 || len(fieldsOf(t, info, mr)) != 0 {
		t.Fatal("the quiet address was not dropped")
	}

	if err := touch(); err != nil {
		t.Fatalf("traffic with room to spare was refused: %v", err)
	}
	if got := fieldsOf(t, info, mr); !slices.Equal(got, []string{ipField(mobileAddr, testTag)}) {
		t.Errorf("fields = %v, want the address back", got)
	}
	if len(live.online(testTag)) != 1 {
		t.Error("the address is not online again")
	}
}

// ...and without room the connection is turned away, until a place frees up.
func TestAnIdleAddressIsTurnedAwayWithoutRoom(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	live := info.GlobalIPLimit.live

	open(t, info, mobileAddr, 2)
	touch := watchOf(t, info, mobileAddr)
	goQuiet(t, info, mobileAddr)
	live.sweepIdle()

	releaseWifi := open(t, info, wifiAddr, 2) // two other devices take the places
	open(t, info, thirdAddr, 2)

	if err := touch(); !errors.Is(err, errTurnedAway) {
		t.Fatalf("traffic with no place left: %v, want errTurnedAway", err)
	}
	if got := fieldsOf(t, info, mr); len(got) != 2 {
		t.Errorf("a turned-away address was written: %v", got)
	}
	if err := touch(); !errors.Is(err, errTurnedAway) {
		t.Errorf("a second try was not checked again: %v", err)
	}

	releaseWifi() // a place frees up
	if err := touch(); err != nil {
		t.Errorf("traffic after a place freed up: %v", err)
	}
}

// A new connection from a dropped address checks it back in the usual way.
func TestANewConnectionRestoresAnIdleAddress(t *testing.T) {
	info, _ := newTestLimiter(t, testTag)
	live := info.GlobalIPLimit.live

	open(t, info, mobileAddr, 2)
	goQuiet(t, info, mobileAddr)
	live.sweepIdle()
	if len(live.online(testTag)) != 0 {
		t.Fatal("the quiet address was not dropped")
	}

	open(t, info, mobileAddr, 2)
	if len(live.online(testTag)) != 1 {
		t.Error("a new connection did not bring the address back")
	}
}

// The heartbeat must not write an idle address back: that would skip the limit check.
func TestTheHeartbeatLeavesIdleAddressesOut(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	live := info.GlobalIPLimit.live

	open(t, info, mobileAddr, 2)
	goQuiet(t, info, mobileAddr)
	live.sweepIdle()
	live.renew()

	if got := fieldsOf(t, info, mr); len(got) != 0 {
		t.Errorf("the heartbeat wrote an idle address: %v", got)
	}
}

// Closing the last connection of an idle address leaves nothing behind.
func TestClosingAnIdleAddress(t *testing.T) {
	info, mr := newTestLimiter(t, testTag)
	live := info.GlobalIPLimit.live

	release := open(t, info, mobileAddr, 2)
	goQuiet(t, info, mobileAddr)
	live.sweepIdle()
	release()

	if got := fieldsOf(t, info, mr); len(got) != 0 {
		t.Errorf("fields = %v after close", got)
	}
	if len(live.entries) != 0 {
		t.Error("the closed address is still tracked")
	}
}

// Limiter.Watch finds an admitted address, and is nil for one that is not tracked.
func TestWatchFindsOnlyTrackedAddresses(t *testing.T) {
	info, _ := newTestLimiter(t, testTag)
	l := &Limiter{InboundInfo: new(sync.Map)}
	l.InboundInfo.Store(testTag, info)

	open(t, info, wifiAddr, 2)
	if l.Watch(testTag, presenceEmail, wifiAddr) == nil {
		t.Error("no activity function for an admitted address")
	}
	if l.Watch(testTag, presenceEmail, thirdAddr) != nil {
		t.Error("an address that was never admitted is tracked")
	}
	if l.Watch("other_tag", presenceEmail, wifiAddr) != nil {
		t.Error("an unknown inbound is tracked")
	}
}
