package kvm

import (
	"context"
	"fmt"
)

// IVTP power control: chassis power driven in-band over the KVM session,
// exactly as JViewer's Power menu does it (IVTPPktHdr / KVMClient):
//
//   - query:  client sends type=34 with status 0; the BMC answers with a
//     type=34 packet whose header status is the power state (1 = on,
//     0 = off). The BMC may also push type=34 unsolicited on changes.
//   - action: client sends type=35 with the command in the header status
//     field; the BMC answers type=36 with 0 = success, nonzero = failure.
//
// This is the alternative to the out-of-band IPMI chassis control used by
// default (internal/power): it needs no separate IPMI credentials or UDP
// 623 reachability, and it works on BMCs where only the KVM port (or a
// single-port tunnel) is exposed — at the cost of requiring a live KVM
// session and the session's power privilege (extendedpriv bit 8).

// PowerAction is an IVTP power-control command code (type=35 status field).
type PowerAction uint16

const (
	PowerOffImmediate PowerAction = 0 // IVTP_POWER_CONTROL_OFF_IMMEDIATE
	PowerOn           PowerAction = 1 // IVTP_POWER_CONTROL_ON
	PowerCycle        PowerAction = 2 // IVTP_POWER_CONTROL_CYCLE
	PowerHardReset    PowerAction = 3 // IVTP_POWER_CONTROL_HARD_RESET
	PowerSoftReset    PowerAction = 5 // IVTP_POWER_CONTROL_SOFT_RESET (ACPI/orderly)
)

func (a PowerAction) String() string {
	switch a {
	case PowerOffImmediate:
		return "power off (immediate)"
	case PowerOn:
		return "power on"
	case PowerCycle:
		return "power cycle"
	case PowerHardReset:
		return "hard reset"
	case PowerSoftReset:
		return "soft reset (ACPI)"
	default:
		return fmt.Sprintf("power action %d", uint16(a))
	}
}

// PowerStatus queries the host power state over the KVM session (type=34).
// It reports true when the host is powered on.
func (c *Client) PowerStatus(ctx context.Context) (bool, error) {
	ch := c.awaitPower(opPowerStatus)
	if err := c.sendHeader(opPowerStatus, 0); err != nil {
		return false, fmt.Errorf("ivtp power status: send: %w", err)
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case status := <-ch:
		return status == 1, nil
	}
}

// PowerControl performs a chassis power action over the KVM session
// (type=35) and waits for the BMC's type=36 verdict (0 = success).
func (c *Client) PowerControl(ctx context.Context, action PowerAction) error {
	ch := c.awaitPower(opPowerControlResp)
	if err := c.sendHeader(opPowerControl, uint16(action)); err != nil {
		return fmt.Errorf("ivtp %s: send: %w", action, err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case status := <-ch:
		if status != 0 {
			return fmt.Errorf("ivtp %s: BMC refused (response status %d)", action, status)
		}
		return nil
	}
}

// LastPowerOn returns the most recent power state observed on the session
// (from a type=34 response or push), and whether any state is known yet.
func (c *Client) LastPowerOn() (on, known bool) {
	return c.powerOn.Load(), c.powerKnown.Load()
}

// awaitPower registers a one-shot waiter for a power response opcode.
func (c *Client) awaitPower(op uint16) chan uint16 {
	c.powerMu.Lock()
	defer c.powerMu.Unlock()
	if c.powerWaiters == nil {
		c.powerWaiters = make(map[uint16]chan uint16)
	}
	ch := make(chan uint16, 1)
	c.powerWaiters[op] = ch
	return ch
}

// deliverPower routes a power packet's header status to its waiter (if
// any) and, for status packets, records the last known power state.
func (c *Client) deliverPower(op, status uint16) {
	if op == opPowerStatus {
		c.powerOn.Store(status == 1)
		c.powerKnown.Store(true)
	}
	c.powerMu.Lock()
	ch := c.powerWaiters[op]
	delete(c.powerWaiters, op)
	c.powerMu.Unlock()
	if ch != nil {
		select {
		case ch <- status:
		default:
		}
	}
}
