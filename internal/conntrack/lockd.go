package conntrack

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
	"time"
)

// Query the host portmapper over loopback. The configured sysctl can be
// zero even while lockd has a dynamically assigned TCP listener.
func lockdPort(ctx context.Context) (uint16, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "udp4", "127.0.0.1:111")
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return 0, err
	}
	var xid [4]byte
	_, _ = rand.Read(xid[:])
	call := xid[:]
	// RPC CALL v2, PMAP v2 GETPORT, AUTH_NONE twice, NLM v4 over TCP.
	for _, word := range []uint32{0, 2, 100000, 2, 3, 0, 0, 0, 0, 100021, 4, 6, 0} {
		call = binary.BigEndian.AppendUint32(call, word)
	}
	if _, err := conn.Write(call); err != nil {
		return 0, err
	}
	var reply [512]byte
	n, err := conn.Read(reply[:])
	if err != nil {
		return 0, err
	}
	return decodePort(reply[:n], binary.BigEndian.Uint32(xid[:]))
}

func decodePort(reply []byte, xid uint32) (uint16, error) {
	// Accept only a matching, accepted SUCCESS reply with a null verifier.
	word := binary.BigEndian.Uint32
	if len(reply) != 28 || word(reply) != xid || word(reply[4:]) != 1 ||
		word(reply[8:]) != 0 || word(reply[12:]) != 0 || word(reply[16:]) != 0 || word(reply[20:]) != 0 {
		return 0, fmt.Errorf("invalid portmapper reply")
	}
	port := word(reply[24:])
	if port > 65535 || (port != 0 && port < 1024) {
		return 0, fmt.Errorf("unexpected lockd port %d", port)
	}
	return uint16(port), nil
}
