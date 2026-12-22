package main

import (
	"net/http"
	"regexp"
	"runtime/debug"
)

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func buildVersion(info *debug.BuildInfo) (string, bool) {
	commit, dirty := "", true
	if info != nil {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				commit = setting.Value
			case "vcs.modified":
				dirty = setting.Value != "false"
			}
		}
	}
	if !commitPattern.MatchString(commit) {
		commit = ""
	}
	return commit, dirty
}

func serveVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	info, _ := debug.ReadBuildInfo()
	commit, dirty := buildVersion(info)
	if commit == "" {
		fail(w, http.StatusServiceUnavailable, "build commit unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"commit": commit, "dirty": dirty})
}
