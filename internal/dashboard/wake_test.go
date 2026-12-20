package dashboard

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
)

type recordingPacketSender struct {
	mutex      sync.Mutex
	sent       []string
	packet     []byte
	failAll    bool
	failTarget string
}

func (sender *recordingPacketSender) Send(_ context.Context, address string, packet []byte) error {
	sender.mutex.Lock()
	defer sender.mutex.Unlock()
	if sender.failAll || (sender.failTarget != "" && strings.Contains(address, sender.failTarget)) {
		return errors.New("send failed")
	}
	sender.sent = append(sender.sent, address)
	if sender.packet == nil {
		sender.packet = append([]byte(nil), packet...)
	}
	return nil
}

type stubWakeProber struct {
	online bool
	calls  int
}

func (prober *stubWakeProber) Probe(context.Context, string) error {
	prober.calls++
	if prober.online {
		return nil
	}
	return errors.New("connection refused")
}

func newTestWakeController(targets ...WakeTargetDefinition) *WakeController {
	return NewWakeController(targets, &recordingPacketSender{}, &stubWakeProber{online: true})
}

func TestWakeMagicPacketLayout(t *testing.T) {
	mac, err := net.ParseMAC("b4:2e:99:f8:1f:aa")
	if err != nil {
		t.Fatalf("parse MAC: %v", err)
	}
	packet := wakeMagicPacket(mac)
	if len(packet) != 102 {
		t.Fatalf("expected a 102-byte magic packet, got %d", len(packet))
	}
	for index := 0; index < 6; index++ {
		if packet[index] != 0xFF {
			t.Fatalf("byte %d: expected 0xFF preamble, got %#x", index, packet[index])
		}
	}
	for round := 0; round < 16; round++ {
		segment := packet[6+round*6 : 6+(round+1)*6]
		if string(segment) != string(mac) {
			t.Fatalf("round %d: expected the MAC repeated, got %x", round, segment)
		}
	}
}

func TestParseMACAddressAcceptsConventionalForms(t *testing.T) {
	for _, value := range []string{"b4:2e:99:f8:1f:aa", "B4:2E:99:F8:1F:AA", "b4-2e-99-f8-1f-aa"} {
		mac, err := parseMACAddress(value)
		if err != nil {
			t.Errorf("%q: unexpected error %v", value, err)
			continue
		}
		if mac.String() != "b4:2e:99:f8:1f:aa" {
			t.Errorf("%q: normalized to %q", value, mac.String())
		}
	}
}

func TestParseMACAddressRejectsMalformedValues(t *testing.T) {
	for _, value := range []string{
		"",
		"b4:2e:99:f8:1f",       // five groups
		"b4:2e:99:f8:1f:aa:cc", // seven groups
		"b42e.99f8.1faa",       // Cisco notation is not accepted
		"b4:2e:99:f8:1f:gg",    // non-hex group
		"b4.2e:99-f8:1f:aa",    // mixed separators
		"b4:2e:99:f8:1f:aa extra",
	} {
		if _, err := parseMACAddress(value); err == nil {
			t.Errorf("%q: expected an error", value)
		}
	}
}

func TestWakeDestinations(t *testing.T) {
	for _, test := range []struct {
		name     string
		target   WakeTargetDefinition
		expected []string
	}{
		{
			name:     "broadcast and unicast",
			target:   WakeTargetDefinition{BroadcastAddress: "192.168.1.255", Address: "192.168.1.75"},
			expected: []string{"192.168.1.255", "192.168.1.75"},
		},
		{
			name:     "unicast only",
			target:   WakeTargetDefinition{Address: "192.168.1.75"},
			expected: []string{"192.168.1.75"},
		},
		{
			name:     "duplicate addresses collapse",
			target:   WakeTargetDefinition{BroadcastAddress: "192.168.1.75", Address: "192.168.1.75"},
			expected: []string{"192.168.1.75"},
		},
		{
			name:     "nothing configured falls back to limited broadcast",
			target:   WakeTargetDefinition{},
			expected: []string{limitedBroadcast},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			destinations := wakeDestinations(test.target)
			if len(destinations) != len(test.expected) {
				t.Fatalf("expected %v, got %v", test.expected, destinations)
			}
			for index := range destinations {
				if destinations[index] != test.expected[index] {
					t.Fatalf("expected %v, got %v", test.expected, destinations)
				}
			}
		})
	}
}

func TestWakeControllerSendsRepeatedPacketsToEveryDestination(t *testing.T) {
	sender := &recordingPacketSender{}
	controller := NewWakeController(
		[]WakeTargetDefinition{{
			ID: "workstation", Name: "Workstation", MACAddress: "b4:2e:99:f8:1f:aa",
			Address: "192.168.1.75", BroadcastAddress: "192.168.1.255", WatchPort: 445,
		}},
		sender, &stubWakeProber{},
	)

	result, err := controller.Wake(context.Background(), "workstation")
	if err != nil {
		t.Fatalf("wake: %v", err)
	}
	if result.TargetID != "workstation" || result.Name != "Workstation" || !result.Watching {
		t.Fatalf("unexpected result: %#v", result)
	}
	if len(sender.sent) != 2*wakePacketRepeat {
		t.Fatalf("expected %d packets, got %d: %v", 2*wakePacketRepeat, len(sender.sent), sender.sent)
	}
	for _, address := range sender.sent {
		if !strings.HasSuffix(address, ":9") {
			t.Fatalf("expected UDP port 9, got %q", address)
		}
	}
	if sender.sent[0] != "192.168.1.255:9" || sender.sent[3] != "192.168.1.75:9" {
		t.Fatalf("unexpected destination order: %v", sender.sent)
	}
	if len(sender.packet) != 102 {
		t.Fatalf("expected a 102-byte packet, got %d bytes", len(sender.packet))
	}
}

func TestWakeControllerFailsWhenNoPacketIsDelivered(t *testing.T) {
	controller := NewWakeController(
		[]WakeTargetDefinition{{ID: "workstation", Name: "Workstation", MACAddress: "b4:2e:99:f8:1f:aa"}},
		&recordingPacketSender{failAll: true}, &stubWakeProber{},
	)
	_, err := controller.Wake(context.Background(), "workstation")
	if !errors.Is(err, ErrWakeFailed) {
		t.Fatalf("expected ErrWakeFailed, got %v", err)
	}
}

func TestWakeControllerReportsUnknownAndHiddenTargets(t *testing.T) {
	controller := NewWakeController(
		[]WakeTargetDefinition{{ID: "hidden", Name: "Hidden", MACAddress: "b4:2e:99:f8:1f:aa", Hidden: true}},
		&recordingPacketSender{}, &stubWakeProber{},
	)
	for _, targetID := range []string{"missing", "hidden"} {
		if _, err := controller.Wake(context.Background(), targetID); !errors.Is(err, ErrWakeTargetNotFound) {
			t.Errorf("wake %q: expected ErrWakeTargetNotFound, got %v", targetID, err)
		}
		if _, err := controller.WakeStatus(context.Background(), targetID); !errors.Is(err, ErrWakeTargetNotFound) {
			t.Errorf("status %q: expected ErrWakeTargetNotFound, got %v", targetID, err)
		}
	}
}

func TestWakeStatusProbesTheWatchedPort(t *testing.T) {
	prober := &stubWakeProber{online: true}
	controller := NewWakeController(
		[]WakeTargetDefinition{{
			ID: "workstation", Name: "Workstation", MACAddress: "b4:2e:99:f8:1f:aa",
			Address: "192.168.1.75", WatchPort: 445,
		}},
		&recordingPacketSender{}, prober,
	)

	status, err := controller.WakeStatus(context.Background(), "workstation")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !status.Watching || !status.Online || prober.calls != 1 {
		t.Fatalf("unexpected status: %#v (calls %d)", status, prober.calls)
	}
}

func TestWakeStatusSkipsTargetsWithoutAWatchPort(t *testing.T) {
	prober := &stubWakeProber{}
	controller := NewWakeController(
		[]WakeTargetDefinition{{ID: "workstation", Name: "Workstation", MACAddress: "b4:2e:99:f8:1f:aa"}},
		&recordingPacketSender{}, prober,
	)

	status, err := controller.WakeStatus(context.Background(), "workstation")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.Watching || status.Online || prober.calls != 0 {
		t.Fatalf("expected an unwatched offline status, got %#v", status)
	}
}

func TestWakeTargetViewsHideHiddenTargets(t *testing.T) {
	views := wakeTargetViews([]WakeTargetDefinition{
		{ID: "workstation", Name: "Workstation", Description: "Office", MACAddress: "b4:2e:99:f8:1f:aa", Address: "192.168.1.75", WatchPort: 445},
		{ID: "secret", Name: "Secret", MACAddress: "b4:2e:99:f8:1f:bb", Hidden: true},
	})
	if len(views) != 1 || views[0].ID != "workstation" || !views[0].Watching {
		t.Fatalf("unexpected views: %#v", views)
	}
}
