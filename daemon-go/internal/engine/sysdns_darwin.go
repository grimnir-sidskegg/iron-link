package engine

import (
	"bytes"
	"fmt"
	"io"
	"net/netip"
	"os/exec"
	"strings"
	"time"
)

// The macOS system resolver does not follow the TUN routes: a resolver on the
// directly connected subnet (the home router) is reached over en0 by a
// more-specific route than auto_route installs, and sing-tun configures no
// system DNS on darwin. So browsers resolve through that resolver and our DNS
// settings never see the query.
//
// The session therefore registers its own resolver with configd for its
// lifetime: a DNS entry pointing at the in-TUN address, with an empty
// supplemental match domain so it matches every name and is ordered ahead of
// the default resolver. It is a TEMPORARY dynamic-store value held by a
// long-lived scutil child: configd drops it as soon as that scutil session
// ends — on detach, and also when the daemon dies, since scutil exits on EOF
// of its stdin. No persistent network setting is ever written.
//
// Interface-scoped queries (an app bound to en0 explicitly) still use en0's
// resolver; that is a macOS design choice that this hook does not change.

const (
	scutilPath     = "/usr/sbin/scutil"
	sysDNSStoreKey = "State:/Network/Service/iron-link-tun/DNS"
)

type systemDNS struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	done  chan struct{}
}

// attachSystemDNS points the system resolver at addrs until detach.
func attachSystemDNS(addrs []netip.Addr) (*systemDNS, error) {
	if len(addrs) == 0 {
		return nil, nil
	}
	cmd := exec.Command(scutilPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start scutil: %w", err)
	}
	s := &systemDNS{cmd: cmd, stdin: stdin, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(s.done) }()

	servers := make([]string, len(addrs))
	for i, a := range addrs {
		servers[i] = a.String()
	}
	script := "d.init\n" +
		"d.add ServerAddresses * " + strings.Join(servers, " ") + "\n" +
		"d.add SupplementalMatchDomains * \"\"\n" +
		"add " + sysDNSStoreKey + " temporary\n"
	if _, err := io.WriteString(stdin, script); err != nil {
		s.detach()
		return nil, fmt.Errorf("write scutil: %w", err)
	}
	// The add is asynchronous to us; confirm configd holds the key.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if sysDNSKeyPresent(servers[0]) {
			return s, nil
		}
		if time.Now().After(deadline) {
			s.detach()
			return nil, fmt.Errorf("scutil did not register %s", sysDNSStoreKey)
		}
		select {
		case <-s.done:
			return nil, fmt.Errorf("scutil exited before registering %s", sysDNSStoreKey)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func sysDNSKeyPresent(server string) bool {
	cmd := exec.Command(scutilPath)
	cmd.Stdin = strings.NewReader("show " + sysDNSStoreKey + "\n")
	var out bytes.Buffer
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return false
	}
	return strings.Contains(out.String(), server)
}

// detach removes the resolver and ends the scutil session. Safe on nil.
func (s *systemDNS) detach() {
	if s == nil {
		return
	}
	_, _ = io.WriteString(s.stdin, "remove "+sysDNSStoreKey+"\nquit\n")
	_ = s.stdin.Close()
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		// Killing the session drops the temporary key just the same.
		_ = s.cmd.Process.Kill()
		<-s.done
	}
}
