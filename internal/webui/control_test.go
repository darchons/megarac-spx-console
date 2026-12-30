package webui

import (
	"context"
	"strings"
	"testing"
)

// fakeTypeSink records the text handed to the HID sink's CutText path.
type fakeTypeSink struct {
	text  string
	calls int
}

func (f *fakeTypeSink) KeyEvent(uint32, bool)        {}
func (f *fakeTypeSink) PointerEvent(int, int, uint8) {}
func (f *fakeTypeSink) CutText(text string) {
	f.text = text
	f.calls++
}

func TestTypeTextTypesText(t *testing.T) {
	sink := &fakeTypeSink{}
	cc := &controlConn{typer: sink}

	rep := cc.typeText("Hello, World!")
	if !rep.OK || rep.Error != "" {
		t.Fatalf("typeText reply = %+v, want OK with no error", rep)
	}
	if sink.calls != 1 || sink.text != "Hello, World!" {
		t.Fatalf("sink got %d calls with %q, want 1 call with the text", sink.calls, sink.text)
	}
}

// TestTypeTextLineEndings checks that CRLF and lone CR line endings are folded
// to a single LF each, so one line break in the prompt sends exactly one Enter
// keystroke instead of two (the HID layer maps both CR and LF to Enter).
func TestTypeTextLineEndings(t *testing.T) {
	sink := &fakeTypeSink{}
	cc := &controlConn{typer: sink}

	rep := cc.typeText("one\r\ntwo\rthree\n")
	if !rep.OK {
		t.Fatalf("typeText reply = %+v, want OK", rep)
	}
	if want := "one\ntwo\nthree\n"; sink.text != want {
		t.Errorf("sink text = %q, want %q", sink.text, want)
	}
}

func TestTypeTextUnavailableWithoutSink(t *testing.T) {
	cc := &controlConn{} // test-pattern mode: no typer wired

	rep := cc.typeText("hello")
	if rep.OK || rep.Error == "" {
		t.Errorf("typeText reply = %+v, want a non-OK reply with an error", rep)
	}
}

func TestTypeTextRejectsEmptyAndOverlong(t *testing.T) {
	sink := &fakeTypeSink{}
	cc := &controlConn{typer: sink}

	if rep := cc.typeText(""); rep.OK || rep.Error == "" {
		t.Errorf("empty text reply = %+v, want a non-OK reply with an error", rep)
	}
	if rep := cc.typeText(strings.Repeat("a", maxTypeTextRunes+1)); rep.OK || rep.Error == "" {
		t.Errorf("overlong text reply = %+v, want a non-OK reply with an error", rep)
	}
	if sink.calls != 0 {
		t.Errorf("sink got %d calls, want 0 for rejected text", sink.calls)
	}
}

// fakePowerHandler is a plain ControlHandler with no BMC operations — the
// IVTP power path's shape.
type fakePowerHandler struct{}

func (fakePowerHandler) Power(context.Context, string) error       { return nil }
func (fakePowerHandler) PowerStatus(context.Context) (bool, error) { return true, nil }

// fakeBMCHandler adds the IPMI-only BMC operations and records them.
type fakeBMCHandler struct {
	fakePowerHandler
	resetCold   *bool
	identifySec int
	bootDevice  string
	bootPersist bool
}

func (f *fakeBMCHandler) BMCReset(_ context.Context, cold bool) error {
	f.resetCold = &cold
	return nil
}
func (f *fakeBMCHandler) Identify(_ context.Context, seconds int) error {
	f.identifySec = seconds
	return nil
}
func (f *fakeBMCHandler) SetBootDevice(_ context.Context, device string, persist bool) error {
	f.bootDevice, f.bootPersist = device, persist
	return nil
}

func TestBMCActionDispatch(t *testing.T) {
	fake := &fakeBMCHandler{}
	cc := &controlConn{ctx: context.Background(), power: fake}

	if rep := cc.bmcAction(ctrlMsg{Action: "cold-reset"}); !rep.OK {
		t.Fatalf("cold-reset reply = %+v, want OK", rep)
	}
	if fake.resetCold == nil || !*fake.resetCold {
		t.Errorf("BMCReset cold = %v, want true", fake.resetCold)
	}
	if rep := cc.bmcAction(ctrlMsg{Action: "warm-reset"}); !rep.OK {
		t.Fatalf("warm-reset reply = %+v, want OK", rep)
	}
	if fake.resetCold == nil || *fake.resetCold {
		t.Errorf("BMCReset cold = %v, want false", fake.resetCold)
	}
	if rep := cc.bmcAction(ctrlMsg{Action: "identify", Seconds: 30}); !rep.OK {
		t.Fatalf("identify reply = %+v, want OK", rep)
	}
	if fake.identifySec != 30 {
		t.Errorf("Identify seconds = %d, want 30", fake.identifySec)
	}
	if rep := cc.bmcAction(ctrlMsg{Action: "bogus"}); rep.OK || rep.Error == "" {
		t.Errorf("bogus action reply = %+v, want a non-OK reply with an error", rep)
	}
}

func TestBootDeviceDispatch(t *testing.T) {
	fake := &fakeBMCHandler{}
	cc := &controlConn{ctx: context.Background(), power: fake}

	if rep := cc.bootDevice(ctrlMsg{Device: "pxe", Persist: true}); !rep.OK {
		t.Fatalf("boot reply = %+v, want OK", rep)
	}
	if fake.bootDevice != "pxe" || !fake.bootPersist {
		t.Errorf("SetBootDevice got (%q, %v), want (pxe, true)", fake.bootDevice, fake.bootPersist)
	}
}

// TestBMCActionsRequireIPMIPath: on a power handler without the BMC
// extension (IVTP mode) the actions are rejected and the capability the
// toolbar keys its visibility on is absent.
func TestBMCActionsRequireIPMIPath(t *testing.T) {
	cc := &controlConn{ctx: context.Background(), power: fakePowerHandler{}}
	if cc.bmcController() != nil {
		t.Fatal("bmcController non-nil for a plain power handler")
	}
	if rep := cc.bmcAction(ctrlMsg{Action: "cold-reset"}); rep.OK || rep.Error == "" {
		t.Errorf("cold-reset reply = %+v, want rejection", rep)
	}
	if rep := cc.bootDevice(ctrlMsg{Device: "bios"}); rep.OK || rep.Error == "" {
		t.Errorf("boot reply = %+v, want rejection", rep)
	}

	cc.power = &fakeBMCHandler{}
	if cc.bmcController() == nil {
		t.Error("bmcController nil for an IPMI power handler")
	}
	cc.power = nil
	if cc.bmcController() != nil {
		t.Error("bmcController non-nil with no power handler")
	}
}
