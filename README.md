# AutoClick

A tiny Windows autoclicker that clicks **slowly enough to be seen**. Press F6 to
start or stop it; the click rate and button-hold time are set on the command
line.

It exists because most autoclickers fire `LEFTDOWN` and `LEFTUP` in the same
instant. Games and other frame-driven programs sample input once per frame, so a
press that begins and ends between two samples never happened. This one holds
the button for a configurable time and paces clicks to a rate the hold actually
allows — so the target registers them.

## Requirements

- Windows 10 or later (x64)
- Go 1.27+ to build from source (`go.mod` pins it). No third-party dependencies.

## Build

```powershell
go build -o autoclick.exe .
```

## Usage

```
autoclick.exe [cps] [holdMs]
```

| Argument | Default | Meaning |
|---|---|---|
| `cps` | `100` | Requested clicks per second, 1–1000 |
| `holdMs` | `20` | Milliseconds the button is held per click, 0–500 |

```powershell
.\autoclick.exe            # 20 ms hold, ~43 CPS
.\autoclick.exe 30         # 30 CPS requested
.\autoclick.exe 40 20      # 40 CPS, 20 ms hold
.\autoclick.exe 10 40      # 10 CPS, 40 ms hold (30 fps targets)
.\autoclick.exe 1000 0     # instant clicks for non-game targets
```

F6 toggles clicking. Ctrl+C quits. Clicks land wherever the mouse pointer is.

### The rate is capped by the hold

A click occupies `hold + 3 ms`, so a request that does not fit is lowered and
reported at startup:

```
CPS 100 too fast for a 20 ms hold, using 43
AutoClick started: OFF @ 43 CPS (hold 20 ms)
F6 toggles clicking on/off. Ctrl+C quits.
```

That line is the whole trade-off: a longer hold is more reliable, a shorter one
is faster.

### Choosing a hold

| Target | Hold | Why |
|---|---|---|
| 60 fps game | 17–20 ms | One frame is 16.7 ms; the press must span a sample |
| 30 fps game | 34–40 ms | One frame is 33.3 ms |
| 120 fps game | 9–11 ms | One frame is 8.3 ms |
| UI app, text, forms | `0` | Event queue reads are immediate; no pacing needed |

Clicks still being dropped means the hold is shorter than the target's frame
interval. Raise it; the startup line tells you what that costs in rate. If the
game refuses clicks above some rate on its own (cooldowns, animation locks), no
hold will help — lower the CPS.

## Troubleshooting

**Nothing happens at all.** Input injection is blocked when the target runs with
higher privileges than the autoclicker. Run `autoclick.exe` as administrator
too. If a press is silently dropped by Windows, the program detects it, prints
the reason, and switches itself off rather than clicking into nothing. It never
leaves the mouse button held: Ctrl+C waits for the press in flight and releases
it.

**F6 does nothing.** Another program owns the hotkey; the autoclicker exits at
startup with an error instead of running with a dead toggle.

**It clicks too slowly.** You asked for more than the hold allows. Lower
`holdMs` (or accept the rate the startup line reports).

## Development

```powershell
go test ./...
go vet ./...
```

Tests cover argument parsing and clamping, the pacing invariant
(`period >= hold + gap`), the clicker's real pacing and failure path, and the
shutdown join.

## Limits

- Clicks at the current pointer position; no coordinate targeting or movement.
- No jitter or humanization; the rate is steady by design.
- Fixed 1–1000 CPS and 0–500 ms hold ranges.
- It does not bypass anti-cheat or elevation restrictions, and should not be
  used where automated input is against the rules.
