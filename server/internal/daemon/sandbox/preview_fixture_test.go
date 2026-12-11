package sandbox

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gorilla/websocket"
)

func previewFixture() int {
	netns, err := os.Readlink("/proc/self/ns/net")
	if err != nil || os.WriteFile("netns", []byte(netns), 0600) != nil {
		return 1
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 1
	}
	var fds []string
	for _, e := range entries {
		if target, e := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); e == nil {
			fds = append(fds, target)
		}
	}
	if err := os.WriteFile("fd-inventory", []byte(strings.Join(fds, "\n")), 0600); err != nil {
		return 1
	}
	access := "accessible"
	if _, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", os.Getppid())); os.IsPermission(err) {
		access = "denied"
	}
	if err := os.WriteFile("helper-fd-access", []byte(access), 0600); err != nil {
		return 1
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("fixture-ready")) })
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		kind, msg, err := c.ReadMessage()
		if err == nil {
			_ = c.WriteMessage(kind, msg)
		}
	})
	if err := http.ListenAndServe("127.0.0.1:41567", mux); err != nil {
		return 1
	}
	return 0
}
