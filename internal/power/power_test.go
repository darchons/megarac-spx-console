package power

import (
	"context"
	"testing"

	ipmi "github.com/bougou/go-ipmi"
)

// The toolbar's boot-device names must map onto the IPMI selectors the BMC
// expects; a typo here would silently boot the wrong device.
func TestBootDeviceSelectors(t *testing.T) {
	want := map[string]ipmi.BootDeviceSelector{
		"default": ipmi.BootDeviceSelectorNoOverride,
		"pxe":     ipmi.BootDeviceSelectorForcePXE,
		"disk":    ipmi.BootDeviceSelectorForceHardDrive,
		"cd":      ipmi.BootDeviceSelectorForceCDROM,
		"bios":    ipmi.BootDeviceSelectorForceBIOSSetup,
	}
	if len(bootDevices) != len(want) {
		t.Fatalf("bootDevices has %d entries, want %d", len(bootDevices), len(want))
	}
	for name, sel := range want {
		if got := bootDevices[name]; got != sel {
			t.Errorf("bootDevices[%q] = %v, want %v", name, got, sel)
		}
	}
}

// Invalid input is rejected before any network session is opened, so these
// run without a BMC.
func TestBMCInputValidation(t *testing.T) {
	c := New("192.0.2.1", 623, "user", "password") // TEST-NET, never reached
	if err := c.SetBootDevice(context.Background(), "floppy", false); err == nil {
		t.Error("SetBootDevice(floppy) = nil error, want unknown-device rejection")
	}
	if err := c.Identify(context.Background(), 256); err == nil {
		t.Error("Identify(256) = nil error, want range rejection")
	}
	if err := c.Identify(context.Background(), -1); err == nil {
		t.Error("Identify(-1) = nil error, want range rejection")
	}
}
