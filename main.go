package main

import (
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	defaultCPS = 100
	minCPS     = 1
	maxCPS     = 1000

	// defaultHold covers one 60 fps frame plus a margin, so a target that
	// samples input per frame still observes the press.
	defaultHold = 20 * time.Millisecond
	// clickGap separates a release from the next press.
	clickGap  = 3 * time.Millisecond
	maxHoldMs = 500

	hotkeyID = 1
	vkF6     = 0x75
	wmHotkey = 0x0312

	inputMouse    = 0
	mouseLeftDown = 0x0002
	mouseLeftUp   = 0x0004

	vkLeftButton = 0x01
	// holdVerifyMin is the shortest hold whose injected press can be confirmed
	// through the async key state without racing the input queue.
	holdVerifyMin = 5 * time.Millisecond
)

var (
	user32             = syscall.NewLazyDLL("user32.dll")
	winmm              = syscall.NewLazyDLL("winmm.dll")
	procRegisterHotKey = user32.NewProc("RegisterHotKey")
	procGetMessage     = user32.NewProc("GetMessageW")
	procTranslateMsg   = user32.NewProc("TranslateMessage")
	procDispatchMsg    = user32.NewProc("DispatchMessageW")
	procSendInput      = user32.NewProc("SendInput")
	procGetAsyncKey    = user32.NewProc("GetAsyncKeyState")
	// procTimeBeginPeriod raises the system timer resolution so time.Sleep does
	// not overshoot by the default ~15 ms tick.
	procTimeBeginPeriod = winmm.NewProc("timeBeginPeriod")
	procTimeEndPeriod   = winmm.NewProc("timeEndPeriod")
)

type mouseInput struct {
	dx, dy      int32
	mouseData   uint32
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

type winInput struct {
	typ uint32
	mi  mouseInput
}

type winMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      struct{ x, y int32 }
}

// parseCPS resolves the clicks-per-second from command-line args.
// Returns the CPS, whether it was clamped, and an error on bad input.
func parseCPS(args []string) (int, bool, error) {
	if len(args) == 0 {
		return defaultCPS, false, nil
	}
	cps, err := strconv.Atoi(args[0])
	if err != nil {
		return 0, false, fmt.Errorf("invalid CPS value %q (use a number, e.g. autoclick.exe 250)", args[0])
	}
	if cps < minCPS || cps > maxCPS {
		if cps < minCPS {
			return minCPS, true, nil
		}
		return maxCPS, true, nil
	}
	return cps, false, nil
}

// options is the resolved command line: what was asked for and what will run.
type options struct {
	requestedCPS int
	cps          int
	cpsClamped   bool
	hold         time.Duration
	holdClamped  bool
}

func parseOptions(args []string) (options, error) {
	if len(args) > 2 {
		return options{}, fmt.Errorf("too many arguments (usage: autoclick.exe [cps] [holdMs])")
	}
	cps, cpsClamped, err := parseCPS(args)
	if err != nil {
		return options{}, err
	}
	opts := options{cps: cps, requestedCPS: cps, cpsClamped: cpsClamped, hold: defaultHold}
	if len(args) == 2 {
		hold, holdClamped, err := parseHoldMs(args[1])
		if err != nil {
			return options{}, err
		}
		opts.hold, opts.holdClamped = hold, holdClamped
	}
	return opts, nil
}

func parseHoldMs(s string) (time.Duration, bool, error) {
	ms, err := strconv.Atoi(s)
	if err != nil {
		return 0, false, fmt.Errorf("invalid hold value %q (use whole milliseconds, e.g. autoclick.exe 100 15)", s)
	}
	if ms < 0 {
		return 0, true, nil
	}
	if ms > maxHoldMs {
		return maxHoldMs * time.Millisecond, true, nil
	}
	return time.Duration(ms) * time.Millisecond, false, nil
}

// effectiveCPS reports the fastest rate a hold leaves room for. A click needs
// hold+gap of wall time to be seen by the target, so anything faster is clamped.
func effectiveCPS(cps int, hold time.Duration) (int, bool) {
	if hold <= 0 {
		return cps, false
	}
	ceiling := int(time.Second / (hold + clickGap))
	if ceiling < 1 {
		ceiling = 1
	}
	if cps > ceiling {
		return ceiling, true
	}
	return cps, false
}

// leftButtonDown reports whether the left mouse button is currently down,
// according to the async key state that SendInput updates.
func leftButtonDown() bool {
	r, _, _ := procGetAsyncKey.Call(vkLeftButton)
	return int16(r) < 0
}

// sendRelease injects a button release. It is also used as the defensive release
// on shutdown, so it never reports success unless SendInput accepted the event.
func sendRelease() error {
	up := winInput{typ: inputMouse, mi: mouseInput{dwFlags: mouseLeftUp}}
	if r, _, err := procSendInput.Call(1, uintptr(unsafe.Pointer(&up)), unsafe.Sizeof(up)); r == 0 {
		return fmt.Errorf("left-up injection failed: %v", err)
	}
	return nil
}

// sendClick injects one press. It holds the button for hold so a target that
// samples input per frame still observes the press, then releases it.
func sendClick(hold time.Duration) error {
	wasDown := leftButtonDown()
	down := winInput{typ: inputMouse, mi: mouseInput{dwFlags: mouseLeftDown}}
	if r, _, err := procSendInput.Call(1, uintptr(unsafe.Pointer(&down)), unsafe.Sizeof(down)); r == 0 {
		return fmt.Errorf("left-down injection failed: %v", err)
	}
	if hold > 0 {
		time.Sleep(hold)
	}

	// SendInput returns success even when UIPI silently drops the event, so
	// confirm the button actually went down. Skipped when it was already held
	// (a real press) or when the hold is too short to sample without racing.
	if !wasDown && hold >= holdVerifyMin && !leftButtonDown() {
		if err := sendRelease(); err != nil {
			return fmt.Errorf("injected press never reached the input state, and releasing it failed too: %v", err)
		}
		return fmt.Errorf("injected press never reached the input state; the target is probably running elevated")
	}

	if err := sendRelease(); err != nil {
		// Never leave the button logically held: try the release once more.
		if err2 := sendRelease(); err2 != nil {
			return fmt.Errorf("%v; retry failed too: %v (release the button manually)", err, err2)
		}
		return err
	}
	return nil
}

// sleepUntil sleeps coarsely then spins the last ~2ms for precise timing.
func sleepUntil(deadline time.Time) {
	for {
		d := time.Until(deadline)
		if d <= 0 {
			return
		}
		if d > 2*time.Millisecond {
			time.Sleep(d - time.Millisecond)
			continue
		}
		for time.Now().Before(deadline) {
		}
		return
	}
}

// clicker drives the click schedule. inject performs one press; report is
// called at most once, when injection turns out to be blocked, so the caller
// can explain it. A failure switches clicking off rather than looping.
func clicker(running, injectBlocked *atomic.Bool, stop <-chan struct{}, cps int, hold time.Duration,
	inject func(time.Duration) error, report func(error)) {
	period := time.Second / time.Duration(cps)
	deadline := time.Now()
	for {
		select {
		case <-stop:
			return
		default:
		}
		if running.Load() {
			if err := inject(hold); err != nil {
				// Switch off before anyone can observe "blocked but running".
				running.Store(false)
				if !injectBlocked.Swap(true) && report != nil {
					report(err)
				}
				continue
			}
			deadline = deadline.Add(period)
			now := time.Now()
			if deadline.Before(now) {
				deadline = now.Add(period)
			}
			sleepUntil(deadline)
		} else {
			deadline = time.Now()
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
}

// clickerHandle owns the clicker's lifecycle: stop issuing clicks, wait for the
// press in flight, then release the button so no exit path can leave it held.
type clickerHandle struct {
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
	release func() error
}

func (h *clickerHandle) shutdown() {
	h.once.Do(func() {
		close(h.stop)
		<-h.done // a press already in flight completes before this returns
		if h.release != nil {
			h.release()
		}
	})
}

// msgLoop pumps the F6 hotkey. Turning clicking on clears a previous injection
// failure, so the explanation is printed again if it is still blocked.
func msgLoop(running, injectBlocked *atomic.Bool, cps int) {
	var m winMsg
	for {
		r, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if r == 0 || int64(r) == -1 {
			return
		}
		if m.message == wmHotkey && m.wParam == hotkeyID {
			for {
				cur := running.Load()
				want := !cur
				if !running.CompareAndSwap(cur, want) {
					continue
				}
				if want {
					injectBlocked.Store(false)
					fmt.Printf("ON  @ %d CPS\n", cps)
				} else {
					fmt.Println("OFF")
				}
				break
			}
			continue
		}
		procTranslateMsg.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMsg.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func main() {
	// With hwnd 0, the hotkey lives on the calling thread's message queue, so
	// that thread must stay put for GetMessage to receive it.
	runtime.LockOSThread()

	opts, err := parseOptions(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		fmt.Fprintln(os.Stderr, "Usage: autoclick.exe [cps] [holdMs]")
		os.Exit(1)
	}
	if opts.cpsClamped {
		fmt.Printf("CPS out of range, using %d (allowed %d-%d)\n", opts.cps, minCPS, maxCPS)
	}
	if opts.holdClamped {
		fmt.Printf("Hold out of range, using %d ms (allowed 0-%d)\n", opts.hold.Milliseconds(), maxHoldMs)
	}

	cps, rateClamped := effectiveCPS(opts.cps, opts.hold)
	if rateClamped {
		fmt.Printf("CPS %d too fast for a %d ms hold, using %d\n", opts.cps, opts.hold.Milliseconds(), cps)
	}

	r, _, _ := procRegisterHotKey.Call(0, hotkeyID, 0, vkF6)
	if r == 0 {
		fmt.Fprintln(os.Stderr, "Error: could not register F6 hotkey (another instance or app owns it?)")
		os.Exit(1)
	}

	procTimeBeginPeriod.Call(1)

	var running atomic.Bool // zero value = starts OFF
	var injectBlocked atomic.Bool
	handle := &clickerHandle{stop: make(chan struct{}), done: make(chan struct{}), release: sendRelease}
	report := func(err error) {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		fmt.Fprintln(os.Stderr, "Input injection is being blocked - this program and the target usually need the same elevation. Try running autoclick.exe as administrator.")
		fmt.Println("OFF")
	}

	go func() {
		clicker(&running, &injectBlocked, handle.stop, cps, opts.hold, sendClick, report)
		close(handle.done)
	}()

	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	go func() {
		<-interrupt
		handle.shutdown() // never exit mid-press: join, then release
		procTimeEndPeriod.Call(1)
		os.Exit(0)
	}()

	fmt.Printf("AutoClick started: OFF @ %d CPS (hold %d ms)\n", cps, opts.hold.Milliseconds())
	fmt.Println("F6 toggles clicking on/off. Ctrl+C quits.")

	msgLoop(&running, &injectBlocked, cps)
	handle.shutdown()
}
