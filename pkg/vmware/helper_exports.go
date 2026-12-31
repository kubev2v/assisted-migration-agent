package vmware

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kubev2v/forklift/pkg/nbd/announce"
)

// HelperAnnouncePort is where a helper's orchestrator announces its exports.
const HelperAnnouncePort = "8443"

const exportWaitLimit = 5 * time.Minute

// Exports usually appear seconds after the IP; each query is local and capped by the client's timeout.
var exportPollInterval = time.Second // a variable so tests poll faster

// WaitForExports waits for the helper announcing at addr (its IP and
// HelperAnnouncePort) to export every disk, and returns their nbds:// URLs in
// disk order. ca, cert and key are the agent's client half of the session TLS, PEM.
func WaitForExports(ctx context.Context, addr string, ca, cert, key []byte, disks []HelperDisk) ([]string, error) {
	ip, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	client, err := announce.NewClient(ca, cert, key)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, exportWaitLimit)
	defer cancel()

	for {
		exports, err := client.Disks(ctx, addr)
		switch {
		case err == nil && len(exports) >= len(disks):
			return matchExports(ip, disks, exports)
		case err != nil && !helperStarting(err):
			return nil, fmt.Errorf("asking the helper at %s for its exports: %w", addr, err)
		}
		select {
		case <-ctx.Done():
			if err == nil {
				_, err = matchExports(ip, disks, exports)
			}
			return nil, fmt.Errorf("the helper at %s did not export every disk within %s: %w", addr, exportWaitLimit, errors.Join(err, ctx.Err()))
		case <-time.After(exportPollInterval):
		}
	}
}

// helperStarting is true for errors of a helper whose orchestrator is not
// listening yet; derived from forklift @e3e36a24 WaitForExports and isStarting.
func helperStarting(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		(errors.As(err, &timeout) && timeout.Timeout())
}

// matchExports finds each disk's export by its UUID; extra exports are ignored.
// Derived from forklift @e3e36a24 pkg/controller/copyappliance/client.go.
func matchExports(ip string, disks []HelperDisk, announced []announce.Export) ([]string, error) {
	byID := make(map[string]announce.Export, len(announced))
	for _, e := range announced {
		if id := normalizeDiskID(e.WWID); id != "" {
			byID[id] = e
		}
	}
	urls := make([]string, 0, len(disks))
	for _, d := range disks {
		e, ok := byID[normalizeDiskID(d.UUID)]
		if d.UUID == "" || !ok {
			return nil, fmt.Errorf("the helper exports no disk with UUID %q (%s)", d.UUID, d.Path)
		}
		urls = append(urls, "nbds://"+net.JoinHostPort(ip, strconv.Itoa(e.Port))+"/")
	}
	return urls, nil
}

// normalizeDiskID strips formatting so a VMware backing UUID matches a guest scsi_id WWID.
func normalizeDiskID(id string) string {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(id), "-", ""))
	// scsi_id prefixes NAA identifiers with "3".
	if strings.HasPrefix(s, "36000c29") {
		s = s[1:]
	}
	return s
}
