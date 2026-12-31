// Package webui serves the embedded noVNC client and bridges its WebSocket to
// the in-process RFB server.
package webui

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"rd450x-console/internal/rfb"
)

// idleGrace is how long the bridge waits after the last noVNC session ends
// before reporting idle. It lets a page reload (a disconnect immediately
// followed by a reconnect) keep the BMC session alive.
const idleGrace = 5 * time.Second

// novnc is a git submodule (novnc/noVNC, pinned to v1.5.0). Run
// `git submodule update --init` after cloning so these files exist at build
// time. Plain `embed novnc` (not `all:`) skips the submodule's .git pointer
// and .github/ — none of which are served at runtime.
//
//go:embed novnc
var novncFiles embed.FS

// assetFiles holds our own toolbar extension (power + virtual-media UI) injected
// into the otherwise-pristine noVNC page at serve time. Kept outside the novnc
// submodule so it stays untouched and updatable. The toolbar is split into ES
// modules under assets/js (entry: js/main.js); go:embed pulls the whole subtree.
//
//go:embed assets/inject.css assets/js
var assetFiles embed.FS

// injectSnippet is spliced in just before </body> of noVNC's vnc.html. It pulls
// in our stylesheet and toolbar entry module without modifying the embedded
// submodule. The entry is loaded as a native ES module (which defers by default,
// so no `defer` attribute), letting it `import` the rest of the toolbar code.
const injectSnippet = `<link rel="stylesheet" href="rd450x/inject.css">` +
	`<script type="module" src="rd450x/js/main.js"></script>` + "\n</body>"

// Serve starts the web server on listen, serving noVNC and a /websockify RFB
// endpoint backed by src/sink. It blocks until ctx is cancelled.
//
// onActive, if non-nil, is invoked when the first noVNC session connects;
// onIdle, if non-nil, once the last session has been gone for idleGrace (the
// tab was closed, not reloaded). The caller uses them to hold the BMC session
// only while someone is watching — releasing the card's tiny session pool
// when idle — without exiting; the web server keeps serving either way.
//
// control, if non-nil, backs the power actions on the /control WebSocket; vmedia,
// if non-nil, backs virtual-media attach/detach on the same socket. A nil handler
// disables its respective actions (e.g. the test-pattern mode with no credentials).
func Serve(ctx context.Context, listen string, src rfb.Source, sink rfb.Sink, openBrowser bool, onActive, onIdle func(), control ControlHandler, vmedia VMediaController) error {
	sub, err := fs.Sub(novncFiles, "novnc")
	if err != nil {
		return err
	}
	assets, err := fs.Sub(assetFiles, "assets")
	if err != nil {
		return err
	}

	// Track live noVNC sessions so a closed tab (no reconnect within the grace
	// period) reports idle, while a page reload does not.
	var (
		connMu     sync.Mutex
		activeConn int
		graceTimer *time.Timer
	)

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(sub)))
	// Our toolbar extension assets, and the injected variant of vnc.html.
	mux.Handle("/rd450x/", http.StripPrefix("/rd450x/", http.FileServer(http.FS(assets))))
	mux.HandleFunc("/vnc.html", func(w http.ResponseWriter, r *http.Request) {
		serveInjectedVNC(w, r, sub)
	})
	// Out-of-band control plane (power / virtual media), separate from the RFB
	// video socket so a control action never stalls framebuffer updates.
	mux.HandleFunc("/control", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			log.Printf("webui: control ws accept: %v", err)
			return
		}
		defer c.CloseNow()
		// Virtual-media read responses carry up to the IUSB 128 KiB max transfer, well
		// over coder/websocket's 32 KiB default read limit — raise it or those frames fail.
		c.SetReadLimit(maxControlFrame)
		// Typing rides the same HID sink as RFB keyboard input. Expose it only
		// when a real BMC session is configured (a control or vmedia handler
		// is present); in test-pattern mode keystrokes have nowhere to go.
		var typer rfb.Sink
		if control != nil || vmedia != nil {
			typer = sink
		}
		serveControl(r.Context(), c, control, vmedia, typer)
	})
	mux.HandleFunc("/websockify", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			InsecureSkipVerify: true, // localhost only
			Subprotocols:       []string{"binary"},
		})
		if err != nil {
			log.Printf("webui: ws accept: %v", err)
			return
		}
		defer c.CloseNow()

		// Session starting: cancel any pending idle report; first viewer
		// re-acquires the BMC session.
		connMu.Lock()
		activeConn++
		first := activeConn == 1
		if graceTimer != nil {
			graceTimer.Stop()
			graceTimer = nil
		}
		connMu.Unlock()
		if first && onActive != nil {
			onActive()
		}

		connCtx := r.Context()
		nc := websocket.NetConn(connCtx, c, websocket.MessageBinary)
		log.Printf("webui: noVNC connected from %s", r.RemoteAddr)
		if err := rfb.Serve(connCtx, nc, src, sink); err != nil {
			log.Printf("webui: rfb session ended: %v", err)
		}

		// Session ended. If nothing reconnects within the grace period (i.e. the
		// tab was closed, not reloaded), report idle so the caller releases
		// the BMC video/web session (the card's session pool is tiny) while
		// the bridge itself keeps serving.
		connMu.Lock()
		activeConn--
		if activeConn == 0 && onIdle != nil {
			graceTimer = time.AfterFunc(idleGrace, func() {
				connMu.Lock()
				idle := activeConn == 0
				connMu.Unlock()
				if idle {
					log.Printf("webui: noVNC idle for %s — releasing BMC session", idleGrace)
					onIdle()
				}
			})
		}
		connMu.Unlock()
	})

	srv := &http.Server{Addr: listen, Handler: mux}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	// resize=off renders the framebuffer 1:1 (no scaling), matching JViewer's
	// pixel-perfect output. Scaling to fit (resize=scale) blurs with bilinear or,
	// with nearest-neighbour, unevenly thickens pixel-font strokes at the
	// fractional zoom factor — so we keep it off.
	url := fmt.Sprintf("http://%s/vnc.html?autoconnect=true&path=websockify&resize=off", listen)
	log.Printf("webui: open %s", url)
	if openBrowser {
		go openURL(url)
	}

	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// serveInjectedVNC serves noVNC's vnc.html with our toolbar extension spliced in
// before </body>, leaving the embedded submodule untouched on disk.
func serveInjectedVNC(w http.ResponseWriter, r *http.Request, sub fs.FS) {
	b, err := fs.ReadFile(sub, "vnc.html")
	if err != nil {
		http.Error(w, "vnc.html not found", http.StatusInternalServerError)
		return
	}
	html := strings.Replace(string(b), "</body>", injectSnippet, 1)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(html))
}

func openURL(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("webui: could not open browser: %v", err)
	}
}
