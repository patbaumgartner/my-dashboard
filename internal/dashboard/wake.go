package dashboard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	ErrWakeTargetNotFound = errors.New("wake target not found")
	ErrWakeTargetBusy     = errors.New("a wake packet for this target is still being sent")
	ErrWakeFailed         = errors.New("no wake packet could be sent")
)

const (
	// UDP/9 is the conventional magic-packet port; some NICs also listen on
	// UDP/7, but port 9 is what virtually every Wake-on-LAN implementation
	// expects.
	wakePort         = 9
	wakePacketRepeat = 3
	wakeRepeatDelay  = 100 * time.Millisecond
	watchDialTimeout = 2 * time.Second
	limitedBroadcast = "255.255.255.255"
)

// macAddressPattern accepts only the two conventional six-group forms, so a
// typo cannot silently widen the set of machines a manifest may wake.
var macAddressPattern = regexp.MustCompile(`^(?:[0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$|^(?:[0-9A-Fa-f]{2}-){5}[0-9A-Fa-f]{2}$`)

func parseMACAddress(value string) (net.HardwareAddr, error) {
	if !macAddressPattern.MatchString(value) {
		return nil, fmt.Errorf("invalid MAC address %q", value)
	}
	mac, err := net.ParseMAC(strings.ReplaceAll(value, "-", ":"))
	if err != nil || len(mac) != 6 {
		return nil, fmt.Errorf("invalid MAC address %q", value)
	}
	return mac, nil
}

// wakeMagicPacket builds the standard 102-byte Wake-on-LAN frame: six 0xFF
// bytes followed by the target MAC repeated sixteen times.
func wakeMagicPacket(mac net.HardwareAddr) []byte {
	packet := make([]byte, 6+16*len(mac))
	for index := 0; index < 6; index++ {
		packet[index] = 0xFF
	}
	for round := 0; round < 16; round++ {
		copy(packet[6+round*len(mac):], mac)
	}
	return packet
}

// wakeDestinations returns the deduplicated packet destinations for a target:
// the explicit broadcast address first, then the unicast address. Without
// either, the limited broadcast address is the only option.
func wakeDestinations(target WakeTargetDefinition) []string {
	candidates := []string{target.BroadcastAddress, target.Address}
	seen := make(map[string]struct{}, len(candidates))
	destinations := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if _, duplicate := seen[candidate]; duplicate {
			continue
		}
		seen[candidate] = struct{}{}
		destinations = append(destinations, candidate)
	}
	if len(destinations) == 0 {
		destinations = append(destinations, limitedBroadcast)
	}
	return destinations
}

// PacketSender delivers one UDP datagram to a host:port address.
type PacketSender interface {
	Send(ctx context.Context, address string, packet []byte) error
}

// UDPPacketSender sends magic packets over UDP from the web process. The
// gateway never sees these packets: waking machines is not a Docker operation.
type UDPPacketSender struct {
	Timeout time.Duration
}

func NewUDPPacketSender() *UDPPacketSender {
	return &UDPPacketSender{Timeout: 2 * time.Second}
}

func (sender *UDPPacketSender) Send(ctx context.Context, address string, packet []byte) error {
	dialer := net.Dialer{Timeout: sender.Timeout}
	connection, err := dialer.DialContext(ctx, "udp", address)
	if err != nil {
		return err
	}
	defer connection.Close()
	if err := connection.SetWriteDeadline(time.Now().Add(sender.Timeout)); err != nil {
		return err
	}
	_, err = connection.Write(packet)
	return err
}

// WakeProber reports whether a host:port accepts a TCP connection. A running
// machine answers; a powered-off or still-booting one does not.
type WakeProber interface {
	Probe(ctx context.Context, hostPort string) error
}

// TCPWakeProber dials a TCP port to decide whether a machine is online. ICMP
// echo would need raw sockets, which the hardened container does not have.
type TCPWakeProber struct {
	Timeout time.Duration
}

func NewTCPWakeProber() *TCPWakeProber {
	return &TCPWakeProber{Timeout: watchDialTimeout}
}

func (prober *TCPWakeProber) Probe(ctx context.Context, hostPort string) error {
	dialer := net.Dialer{Timeout: prober.Timeout}
	connection, err := dialer.DialContext(ctx, "tcp", hostPort)
	if err != nil {
		return err
	}
	return connection.Close()
}

// WakeController powers on manifest-declared machines. Only targets listed in
// the manifest can be woken and only through fixed destinations, so the API
// surface carries no attacker-chosen addresses.
type WakeController struct {
	targets map[string]WakeTargetDefinition
	locks   map[string]*sync.Mutex
	sender  PacketSender
	prober  WakeProber
}

func NewWakeController(definitions []WakeTargetDefinition, sender PacketSender, prober WakeProber) *WakeController {
	controller := &WakeController{
		targets: make(map[string]WakeTargetDefinition, len(definitions)),
		locks:   make(map[string]*sync.Mutex, len(definitions)),
		sender:  sender,
		prober:  prober,
	}
	for _, target := range definitions {
		controller.targets[target.ID] = target
		controller.locks[target.ID] = &sync.Mutex{}
	}
	return controller
}

func (controller *WakeController) Wake(ctx context.Context, targetID string) (WakeResult, error) {
	target, exists := controller.targets[targetID]
	if !exists || target.Hidden {
		return WakeResult{}, ErrWakeTargetNotFound
	}

	operationLock := controller.locks[targetID]
	if !operationLock.TryLock() {
		return WakeResult{}, ErrWakeTargetBusy
	}
	defer operationLock.Unlock()

	mac, err := parseMACAddress(target.MACAddress)
	if err != nil {
		// Manifest validation already rejects malformed MACs; this guards
		// against controllers wired without that check.
		return WakeResult{}, fmt.Errorf("wake target %q: %w", targetID, err)
	}

	packet := wakeMagicPacket(mac)
	delivered := 0
	for _, destination := range wakeDestinations(target) {
		for attempt := 0; attempt < wakePacketRepeat; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(wakeRepeatDelay):
				}
			}
			address := net.JoinHostPort(destination, strconv.Itoa(wakePort))
			// An ICMP "port unreachable" from a host that is already awake
			// and does not listen on the magic-packet port surfaces as
			// ECONNREFUSED on the next write. The machine answered, so it
			// counts as delivered.
			if err := controller.sender.Send(ctx, address, packet); err == nil ||
				errors.Is(err, syscall.ECONNREFUSED) {
				delivered++
			}
		}
	}
	if delivered == 0 {
		return WakeResult{}, ErrWakeFailed
	}

	return WakeResult{
		TargetID: target.ID,
		Name:     target.Name,
		Watching: target.WatchPort > 0 && target.Address != "",
	}, nil
}

// WakeStatus reports whether the watched port of a target accepts connections.
// Targets without a watch port are never polled; Watching tells the frontend
// to skip the status loop for them.
func (controller *WakeController) WakeStatus(ctx context.Context, targetID string) (WakeStatusResponse, error) {
	target, exists := controller.targets[targetID]
	if !exists || target.Hidden {
		return WakeStatusResponse{}, ErrWakeTargetNotFound
	}

	status := WakeStatusResponse{
		TargetID: target.ID,
		Name:     target.Name,
		Watching: target.WatchPort > 0 && target.Address != "",
	}
	if !status.Watching {
		return status, nil
	}
	address := net.JoinHostPort(target.Address, strconv.Itoa(target.WatchPort))
	status.Online = controller.prober.Probe(ctx, address) == nil
	return status, nil
}

func wakeTargetViews(definitions []WakeTargetDefinition) []WakeTargetView {
	views := make([]WakeTargetView, 0, len(definitions))
	for _, target := range definitions {
		if target.Hidden {
			continue
		}
		views = append(views, WakeTargetView{
			ID:          target.ID,
			Name:        target.Name,
			Description: target.Description,
			Icon:        target.Icon,
			Watching:    target.WatchPort > 0 && target.Address != "",
		})
	}
	return views
}
