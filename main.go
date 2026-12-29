package main

import (
	"errors"
	"flag"
	"fmt"
	"image/color"
	"log/slog"
	"os"
	"time"

	ui "github.com/metaspartan/gotui"
)

// version and builtBy are set at build time via -ldflags "-X main.version=..."
// and "-X main.builtBy=..." (see Makefile).
var (
	version = "dev"
	builtBy = "dev"
)

func main() {
	configPath := flag.String("config", "config.toml", "path to the TOML config file")
	flag.Parse()

	if flag.Arg(0) == "version" {
		fmt.Printf("rackwatch %s (built by %s)\n", version, builtBy)
		return
	}
	if flag.Arg(0) == "validate" {
		// The file to check may follow the command; it defaults to -config.
		path := *configPath
		if flag.NArg() > 1 {
			path = flag.Arg(1)
		}
		cfg, err := validateConfig(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "rackwatch:", err)
			os.Exit(1)
		}
		fmt.Printf("%s: OK (%d hosts)\n", path, len(cfg.Hosts))
		return
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rackwatch:", err)
		os.Exit(1)
	}
	if cfg.Log.Debug {
		logLevel.Set(slog.LevelDebug)
	}
	err = run(cfg)
	if errors.Is(err, errRestart) {
		err = restartSelf()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rackwatch:", err)
		os.Exit(1)
	}
}

func run(cfg config) error {
	hosts := make([]*hostState, len(cfg.Hosts))
	for i, hc := range cfg.Hosts {
		hosts[i] = newHostState(hc)
	}

	// Loaded before the terminal is taken over, so a bad picture's error shows.
	var rack *rackImage
	if cfg.Web.Enabled && cfg.Web.Custom != "" {
		var err error
		bg := themes[cfg.Dashboard.Theme].forTerminal(false).base.Bg.Hex()
		rack, err = loadRackImage(cfg.Web.Custom, color.RGBA{uint8(bg >> 16), uint8(bg >> 8), uint8(bg), 0xff}) // #nosec G115 -- bytes of a 24-bit color
		if err != nil {
			return err
		}
	}

	console := onLinuxConsole()
	if console {
		// Registered before ui.Close, so it runs after the screen is released.
		defer themes[cfg.Dashboard.Theme].setConsolePalette(os.Stdout)()
	}
	if err := ui.Init(); err != nil {
		return fmt.Errorf("initializing terminal: %w", err)
	}
	defer ui.Close()

	// Telegram and ntfy alerts are sent in the background, like polls.
	// Without them alertResults stays nil and quiet.
	alerts, alertResults := newAlerters(cfg, len(hosts))
	checkAlerts := func() {
		for _, a := range alerts {
			a.check(time.Now(), hosts, cfg.Dashboard.StaleAfter.Duration, cfg.Dashboard.DownAfter.Duration)
		}
	}

	dash := newDashboard(cfg, hosts)
	dash.alerts = alerts

	// The web dashboard gets a snapshot after every change; a refresh from the
	// browser arrives like the refresh button. Without it webRefresh stays nil.
	var web *webServer
	var webRefresh <-chan struct{}
	publish := func() {}
	if cfg.Web.Enabled {
		web = newWebServer(rack)
		publish = func() { web.publish(newWebSnapshot(dash, time.Now())) }
		publish()
		if err := web.start(cfg.Web.Listen); err != nil {
			return err
		}
		defer web.stop()
		webRefresh = web.refresh
	}
	savers := newScreensavers(cfg.Screensaver.Style, console)
	saver := savers[0]
	nextSaver := 0 // the one to show next time
	saverOn := false
	// The black-out period blanks the screen, and on the Linux console turns
	// the display off; a key or touch shows the dashboard for blackoutWake.
	// Polls and alerts carry on meanwhile.
	black := newBlank(console)
	dark := false           // the black-out screen is showing
	var wakeUntil time.Time // during black-out, a key or touch shows the dashboard until then
	var stopSaver func()
	defer func() {
		if dark && console {
			blankConsole(false)
		}
	}()
	updateDark := func(now time.Time) {
		want := cfg.Blackout.active(now) && !now.Before(wakeUntil)
		if want == dark {
			return
		}
		dark = want
		if dark {
			blackoutLog.Info("screen off")
			stopSaver()
			if console {
				black.th.setConsolePalette(os.Stdout)
				// Draw the black screen before switching the display off: the
				// console draws nothing while blanked, and if the display comes
				// back on by itself it shows what was drawn last.
				w, h := ui.TerminalDimensions()
				black.SetRect(0, 0, w, h)
				ui.Render(black)
				blankConsole(true)
			}
			return
		}
		blackoutLog.Info("screen on")
		// The black screen covers the margins too, which the dashboard doesn't repaint.
		ui.Clear()
		if console {
			blankConsole(false)
			themes[cfg.Dashboard.Theme].setConsolePalette(os.Stdout)
		}
	}
	render := func() {
		updateDark(time.Now())
		w, h := ui.TerminalDimensions()
		if dark {
			black.SetRect(0, 0, w, h)
			ui.Render(black)
			return
		}
		if saverOn {
			saver.SetRect(0, 0, w, h)
			ui.Render(saver)
			return
		}
		// Margins skip rows and columns the physical screen hides behind its bezel.
		m := cfg.Dashboard
		dash.SetRect(m.MarginLeft, m.MarginTop, w-m.MarginRight, h-m.MarginBottom)
		dash.now = time.Now()
		ui.Render(dash)
	}

	// The screensaver starts every interval and runs for duration, or until a
	// key, click or touch. Nil channels stay quiet while it's off.
	var saverStart, saverEnd, frames <-chan time.Time
	var frameTicker *time.Ticker
	if cfg.Screensaver.Enabled {
		t := time.NewTicker(cfg.Screensaver.Interval.Duration)
		defer t.Stop()
		saverStart = t.C
	}
	var blackoutTicks <-chan time.Time
	if cfg.Blackout.Enabled {
		t := time.NewTicker(blackoutCheck)
		defer t.Stop()
		blackoutTicks = t.C
	}
	stopSaver = func() {
		if !saverOn {
			return
		}
		saverOn = false
		frameTicker.Stop()
		saverEnd, frames = nil, nil
		// The screensaver covers the margins too, which the dashboard doesn't repaint.
		ui.Clear()
		if console {
			// Swap the screensaver's colors back out for the theme's.
			themes[cfg.Dashboard.Theme].setConsolePalette(os.Stdout)
		}
	}
	startSaver := func() {
		if saverOn {
			return
		}
		saverOn = true
		saver = savers[nextSaver]
		nextSaver = (nextSaver + 1) % len(savers)
		frameTicker = time.NewTicker(saverFrame)
		frames = frameTicker.C
		saverEnd = time.After(cfg.Screensaver.Duration.Duration)
		if console {
			saver.consoleTheme().setConsolePalette(os.Stdout)
		}
	}

	// Each host has at most one poll in flight, so a slow or unreachable
	// source never blocks the UI or the other hosts, and polls never pile up.
	timeout := max(cfg.refresh(), 2*time.Second)
	results := make(chan pollResult, len(hosts))
	pollAll := func() {
		for i, h := range hosts {
			if !h.inFlight {
				h.poll(i, timeout, results)
			}
		}
	}

	pollAll()
	render()

	// A tap on restart arms it; a second tap before restartEnd fires restarts.
	var touch touchTracker
	var restartEnd <-chan time.Time
	disarm := func() {
		dash.restartArmed = false
		restartEnd = nil
	}

	ticker := time.NewTicker(cfg.refresh())
	defer ticker.Stop()
	events := ui.PollEvents()
	if cfg.Touch.Enabled {
		// Touches come in alongside the terminal's events, as mouse events.
		merged := make(chan ui.Event)
		go func(terminal <-chan ui.Event) {
			for e := range terminal {
				merged <- e
			}
		}(events)
		go readTouchscreen(cfg.Touch, merged)
		events = merged
	}
	for {
		select {
		case e := <-events:
			// Tracked before the screensaver and black-out see the event, so
			// the finger that ends them doesn't also tap a button.
			at, tapped := touch.tap(e)
			if now := time.Now(); deliberate(e) && e.ID != "<C-c>" && cfg.Blackout.active(now) {
				// Keep the dashboard up while it's being used.
				if dark {
					blackoutLog.Info("screen woken", "by", e.ID)
				}
				wakeUntil = now.Add(blackoutWake)
				if dark {
					render()
					continue
				}
			}
			if saverOn && deliberate(e) && e.ID != "<C-c>" {
				stopSaver()
				render()
				continue
			}
			if tapped {
				b := buttonAt(dash.buttons, at.X, at.Y)
				touchLog.Debug("tap", "x", at.X, "y", at.Y, "button", b)
				switch b {
				case buttonRestart:
					if dash.restartArmed {
						return errRestart
					}
					dash.restartArmed = true
					restartEnd = time.After(restartConfirm)
				case buttonRefresh:
					disarm()
					pollAll()
				default:
					disarm()
				}
			}
			switch e.ID {
			case "q", "<C-c>", "<Escape>":
				return nil
			case "r":
				pollAll()
			case "<Resize>":
				ui.Clear()
			}
			render()
		case r := <-results:
			hosts[r.host].apply(r)
			checkAlerts()
			publish()
			render()
		case r := <-alertResults:
			r.alerter.apply(r, time.Now())
			publish()
			render()
		case <-ticker.C:
			pollAll()
			checkAlerts()
			publish()
			render()
		case <-webRefresh:
			pollAll()
		case <-saverStart:
			if !dark {
				startSaver()
			}
			render()
		case <-frames:
			saver.step()
			render()
		case <-saverEnd:
			stopSaver()
			render()
		case <-blackoutTicks:
			render()
		case <-restartEnd:
			disarm()
			render()
		}
	}
}
