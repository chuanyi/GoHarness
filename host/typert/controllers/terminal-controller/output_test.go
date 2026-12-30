package terminalcontroller

import "testing"

func TestTerminalOutputWaitsForCompleteUTF8(t *testing.T) {
	chunk := []byte("ANSI\x1b[0m中文")
	for cut := 0; cut <= len(chunk); cut++ {
		end := completeUTF8Prefix(chunk[:cut])
		switch cut {
		case 9, 10:
			if end != 8 {
				t.Fatalf("first partial rune %d: %d", cut, end)
			}
		case 12, 13:
			if end != 11 {
				t.Fatalf("second partial rune %d: %d", cut, end)
			}
		default:
			if end != cut {
				t.Fatalf("unexpected partial rune %d: %d", cut, end)
			}
		}
	}
}

func TestLateTerminalFollowerCanDrainExitedSnapshot(t *testing.T) {
	controller := &Controller{}
	state := &browserTerminal{outputDone: true}
	ch, closeSubscription := controller.subscribeOutput(state)
	defer closeSubscription()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("unexpected chunk")
		}
	default:
		t.Fatal("follower would wait after PTY drain")
	}
}
