package input

import (
	"io"
	"testing"
	"time"
)

func TestDecodeOSCDiscardsLateRepliesAndPreservesAltBracket(t *testing.T) {
	t.Run("BEL terminated OSC 11 is silently consumed", func(t *testing.T) {
		raw := []byte("\x1b]11;rgb:ffff/ffff/ffff\x07a")
		ev, n := decode(raw, false)
		if ev != nil || n != len(raw)-1 {
			t.Fatalf("decode(BEL OSC 11) = (%#v, %d), want (nil, %d)", ev, n, len(raw)-1)
		}
		ev2, n2 := decode(raw[n:], false)
		k, ok := ev2.(Key)
		if !ok || n2 != 1 || string(k.Runes) != "a" {
			t.Fatalf("trailing key = (%#v, %d), want Key('a')", ev2, n2)
		}
	})

	t.Run("ST terminated OSC 11 is silently consumed", func(t *testing.T) {
		raw := []byte("\x1b]11;rgb:0d0d/1111/1717\x1b\\b")
		ev, n := decode(raw, false)
		if ev != nil || n != len(raw)-1 {
			t.Fatalf("decode(ST OSC 11) = (%#v, %d), want (nil, %d)", ev, n, len(raw)-1)
		}
	})

	t.Run("bare ESC ] flushes as Alt+]", func(t *testing.T) {
		raw := []byte("\x1b]")
		if ev, n := decode(raw, false); ev != nil || n != 0 {
			t.Fatalf("unflushed ESC ] = (%#v, %d), want (nil, 0)", ev, n)
		}
		ev, n := decode(raw, true)
		k, ok := ev.(Key)
		if !ok || n != 2 || k.Mod != ModAlt || string(k.Runes) != "]" {
			t.Fatalf("flushed ESC ] = (%#v, %d), want Alt+]", ev, n)
		}
	})

	t.Run("chunked late OSC 11 through Reader leaks no events", func(t *testing.T) {
		pr, pw := io.Pipe()
		r := NewReader(pr)
		r.SetEscapeDelay(30 * time.Millisecond)
		go r.Run()
		defer r.Close()

		go func() {
			_, _ = pw.Write([]byte("\x1b]11;rgb:ffff/"))
			time.Sleep(5 * time.Millisecond)
			_, _ = pw.Write([]byte("ffff/ffff\x07"))
			_, _ = pw.Write([]byte("z"))
			_ = pw.Close()
		}()

		select {
		case ev := <-r.Events():
			k, ok := ev.(Key)
			if !ok || string(k.Runes) != "z" {
				t.Fatalf("expected only 'z' after chunked OSC 11, got %#v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for 'z'")
		}
	})
}
