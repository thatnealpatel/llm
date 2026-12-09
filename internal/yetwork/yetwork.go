// Package yetwork defines Yah's HTTP identity and
// internal networking protocols, including live-session
// registration and version probing.
package yetwork

import (
	"encoding/json/v2"
	"net/http"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}
