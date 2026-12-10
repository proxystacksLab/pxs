package tui

import (
	"bytes"
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

type KeyKind int

const (
	KeyRune KeyKind = iota
	KeyEnter
	KeyNewline
	KeyPaste
	KeyBackspace
	KeyDelete
	KeyTab
	KeyShiftTab
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyHome
	KeyEnd
	KeyWordLeft
	KeyWordRight
	KeyEscape
	KeyCtrlA
	KeyCtrlC
	KeyCtrlD
	KeyCtrlE
	KeyCtrlG
	KeyCtrlK
	KeyCtrlL
	KeyCtrlO
	KeyCtrlR
	KeyCtrlU
	KeyCtrlV
	KeyCtrlW
	KeyCtrlZ
)

type KeyEvent struct {
	Kind KeyKind
	Rune rune
	Text string
}

const escTimeout = 25 * time.Millisecond

// InputParser incrementally decodes raw terminal bytes into KeyEvents, handling
// bracketed paste (\x1b[200~...\x1b[201~), Shift/Alt+Enter newlines, CSI/SS3 arrows,
// UTF-8 runes, and standalone Esc disambiguation.
type InputParser struct {
	buf       []byte
	inPaste   bool
	pasteBuf  bytes.Buffer
	escSeenAt time.Time
}

func (p *InputParser) Feed(chunk []byte, now time.Time) []KeyEvent {
	if len(chunk) > 0 {
		p.buf = append(p.buf, chunk...)
	}
	var events []KeyEvent

	for len(p.buf) > 0 {
		if p.inPaste {
			endIdx := bytes.Index(p.buf, []byte("\x1b[201~"))
			if endIdx >= 0 {
				p.pasteBuf.Write(p.buf[:endIdx])
				p.buf = p.buf[endIdx+6:]
				p.inPaste = false
				pasted := normalizePasteNewlines(p.pasteBuf.String())
				p.pasteBuf.Reset()
				if pasted != "" {
					events = append(events, KeyEvent{Kind: KeyPaste, Text: pasted})
				}
				continue
			}
			// Keep up to 5 trailing bytes in case "\x1b[201~" spans read chunks
			if len(p.buf) > 5 {
				flush := len(p.buf) - 5
				p.pasteBuf.Write(p.buf[:flush])
				p.buf = p.buf[flush:]
			}
			break
		}

		b := p.buf[0]
		if b == 0x1b {
			if len(p.buf) == 1 {
				if p.escSeenAt.IsZero() {
					p.escSeenAt = now
				}
				break
			}
			p.escSeenAt = time.Time{}

			next := p.buf[1]
			// Alt+Enter (\x1b\r or \x1b\n) inserts newline
			if next == '\r' || next == '\n' {
				p.buf = p.buf[2:]
				events = append(events, KeyEvent{Kind: KeyNewline})
				continue
			}
			if next == '[' {
				ev, consumed, enterPaste, needMore := parseCSI(p.buf)
				if needMore {
					break
				}
				p.buf = p.buf[consumed:]
				if enterPaste {
					p.inPaste = true
					p.pasteBuf.Reset()
					continue
				}
				if ev.Kind != 0 || ev.Rune != 0 {
					events = append(events, ev)
				}
				continue
			}
			if next == 'O' {
				if len(p.buf) < 3 {
					break
				}
				code := p.buf[2]
				p.buf = p.buf[3:]
				switch code {
				case 'A':
					events = append(events, KeyEvent{Kind: KeyUp})
				case 'B':
					events = append(events, KeyEvent{Kind: KeyDown})
				case 'C':
					events = append(events, KeyEvent{Kind: KeyRight})
				case 'D':
					events = append(events, KeyEvent{Kind: KeyLeft})
				case 'H':
					events = append(events, KeyEvent{Kind: KeyHome})
				case 'F':
					events = append(events, KeyEvent{Kind: KeyEnd})
				}
				continue
			}
			// Alt+b / Alt+f word movement, Alt+Backspace
			p.buf = p.buf[2:]
			switch next {
			case 'b', 'B':
				events = append(events, KeyEvent{Kind: KeyWordLeft})
			case 'f', 'F':
				events = append(events, KeyEvent{Kind: KeyWordRight})
			case 0x7f, 0x08:
				events = append(events, KeyEvent{Kind: KeyCtrlW})
			}
			continue
		}

		p.escSeenAt = time.Time{}

		// Control bytes
		if b < 0x20 || b == 0x7f {
			p.buf = p.buf[1:]
			switch b {
			case '\r':
				events = append(events, KeyEvent{Kind: KeyEnter})
			case '\n':
				// Ctrl+J in raw mode -> newline
				events = append(events, KeyEvent{Kind: KeyNewline})
			case '\t':
				events = append(events, KeyEvent{Kind: KeyTab})
			case 0x7f, 0x08:
				events = append(events, KeyEvent{Kind: KeyBackspace})
			case 1:
				events = append(events, KeyEvent{Kind: KeyCtrlA})
			case 3:
				events = append(events, KeyEvent{Kind: KeyCtrlC})
			case 4:
				events = append(events, KeyEvent{Kind: KeyCtrlD})
			case 5:
				events = append(events, KeyEvent{Kind: KeyCtrlE})
			case 7:
				events = append(events, KeyEvent{Kind: KeyCtrlG})
			case 11:
				events = append(events, KeyEvent{Kind: KeyCtrlK})
			case 12:
				events = append(events, KeyEvent{Kind: KeyCtrlL})
			case 15:
				events = append(events, KeyEvent{Kind: KeyCtrlO})
			case 18:
				events = append(events, KeyEvent{Kind: KeyCtrlR})
			case 21:
				events = append(events, KeyEvent{Kind: KeyCtrlU})
			case 22:
				events = append(events, KeyEvent{Kind: KeyCtrlV})
			case 23:
				events = append(events, KeyEvent{Kind: KeyCtrlW})
			case 26:
				events = append(events, KeyEvent{Kind: KeyCtrlZ})
			}
			continue
		}

		// UTF-8 rune
		if !utf8.FullRune(p.buf) {
			break
		}
		r, w := utf8.DecodeRune(p.buf)
		p.buf = p.buf[w:]
		if r == utf8.RuneError && w == 1 {
			continue
		}
		events = append(events, KeyEvent{Kind: KeyRune, Rune: r})
	}

	return events
}

// FlushTimeout resolves a buffered lone ESC byte into KeyEscape once escTimeout elapses.
func (p *InputParser) FlushTimeout(now time.Time) []KeyEvent {
	if !p.inPaste && len(p.buf) == 1 && p.buf[0] == 0x1b && !p.escSeenAt.IsZero() && now.Sub(p.escSeenAt) >= escTimeout {
		p.buf = p.buf[:0]
		p.escSeenAt = time.Time{}
		return []KeyEvent{{Kind: KeyEscape}}
	}
	return nil
}

func (p *InputParser) PendingEscTimeout() bool {
	return !p.inPaste && len(p.buf) == 1 && p.buf[0] == 0x1b && !p.escSeenAt.IsZero()
}

func parseCSI(buf []byte) (ev KeyEvent, consumed int, enterPaste bool, needMore bool) {
	// buf starts with ESC [
	i := 2
	for i < len(buf) {
		b := buf[i]
		if b >= 0x40 && b <= 0x7E {
			seq := string(buf[:i+1])
			params := string(buf[2:i])
			final := b
			switch final {
			case 'A':
				return KeyEvent{Kind: KeyUp}, i + 1, false, false
			case 'B':
				return KeyEvent{Kind: KeyDown}, i + 1, false, false
			case 'C':
				if strings.Contains(params, ";3") || strings.Contains(params, ";5") {
					return KeyEvent{Kind: KeyWordRight}, i + 1, false, false
				}
				return KeyEvent{Kind: KeyRight}, i + 1, false, false
			case 'D':
				if strings.Contains(params, ";3") || strings.Contains(params, ";5") {
					return KeyEvent{Kind: KeyWordLeft}, i + 1, false, false
				}
				return KeyEvent{Kind: KeyLeft}, i + 1, false, false
			case 'H':
				return KeyEvent{Kind: KeyHome}, i + 1, false, false
			case 'F':
				return KeyEvent{Kind: KeyEnd}, i + 1, false, false
			case 'Z':
				return KeyEvent{Kind: KeyShiftTab}, i + 1, false, false
			case '~':
				switch params {
				case "1", "7":
					return KeyEvent{Kind: KeyHome}, i + 1, false, false
				case "4", "8":
					return KeyEvent{Kind: KeyEnd}, i + 1, false, false
				case "3":
					return KeyEvent{Kind: KeyDelete}, i + 1, false, false
				case "200":
					return KeyEvent{}, i + 1, true, false
				case "27;2;13", "27;5;13":
					return KeyEvent{Kind: KeyNewline}, i + 1, false, false
				}
			case 'u':
				// Kitty keyboard protocol (Shift+Enter / Ctrl+Enter / plain Enter)
				if seq == "\x1b[13;2u" || seq == "\x1b[13;5u" || seq == "\x1b[13;3u" {
					return KeyEvent{Kind: KeyNewline}, i + 1, false, false
				}
				if seq == "\x1b[13u" {
					return KeyEvent{Kind: KeyEnter}, i + 1, false, false
				}
			}
			return KeyEvent{}, i + 1, false, false
		}
		i++
		if i > 64 {
			return KeyEvent{}, i, false, false
		}
	}
	return KeyEvent{}, 0, false, true
}

func normalizePasteNewlines(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

// StartInputReader spawns a background goroutine reading raw bytes from r and emitting KeyEvents.
func StartInputReader(r io.Reader) (<-chan KeyEvent, func()) {
	eventsCh := make(chan KeyEvent, 128)
	rawCh := make(chan []byte, 64)
	errCh := make(chan error, 1)
	stopCh := make(chan struct{})

	go func() {
		defer close(rawCh)
		var buf [256]byte
		for {
			n, err := r.Read(buf[:])
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				select {
				case rawCh <- cp:
				case <-stopCh:
					return
				}
			}
			if err != nil {
				select {
				case errCh <- err:
				default:
				}
				return
			}
		}
	}()

	go func() {
		defer close(eventsCh)
		var parser InputParser
		var escTimer *time.Timer
		var escC <-chan time.Time

		stopTimer := func() {
			if escTimer != nil {
				escTimer.Stop()
				escTimer = nil
				escC = nil
			}
		}

		emitAll := func(evs []KeyEvent) bool {
			for _, ev := range evs {
				select {
				case eventsCh <- ev:
				case <-stopCh:
					return false
				}
			}
			return true
		}

		for {
			select {
			case <-stopCh:
				stopTimer()
				return
			case chunk, ok := <-rawCh:
				if !ok {
					stopTimer()
					_ = emitAll(parser.FlushTimeout(time.Now().Add(escTimeout)))
					return
				}
				stopTimer()
				if !emitAll(parser.Feed(chunk, time.Now())) {
					return
				}
				if parser.PendingEscTimeout() {
					escTimer = time.NewTimer(escTimeout)
					escC = escTimer.C
				}
			case now := <-escC:
				escTimer = nil
				escC = nil
				if !emitAll(parser.FlushTimeout(now)) {
					return
				}
			case <-errCh:
				stopTimer()
				_ = emitAll(parser.FlushTimeout(time.Now().Add(escTimeout)))
				return
			}
		}
	}()

	stop := func() {
		select {
		case <-stopCh:
		default:
			close(stopCh)
		}
	}
	return eventsCh, stop
}
