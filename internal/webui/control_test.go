package webui

import (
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
