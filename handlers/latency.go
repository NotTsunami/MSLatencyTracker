// Package handlers contains the HTTP handlers for the API.
package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"mslatencytracker/config"
	"mslatencytracker/store"
)

// obj is shorthand for an ad-hoc JSON object.
type obj = map[string]any

// Handler holds the dependencies the route functions need.
type Handler struct {
	store *store.Store
}

// New builds a Handler.
func New(s *store.Store) *Handler {
	return &Handler{store: s}
}

// Register attaches all routes to mux under the given prefix (e.g. "/api/v1").
func (h *Handler) Register(mux *http.ServeMux, prefix string) {
	mux.HandleFunc("GET "+prefix+"/worlds", h.listWorlds)
	mux.HandleFunc("GET "+prefix+"/{world}/latency", h.worldLatency)
	mux.HandleFunc("GET "+prefix+"/{world}/{channel}/latency", h.channelLatency)
	mux.HandleFunc("GET "+prefix+"/{world}/{channel}/latency/average", h.channelAverage)
	mux.HandleFunc("GET "+prefix+"/{world}/{channel}/latency/history", h.channelHistory)
}

// WriteJSON writes v as a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("Failed to write response: %v", err)
	}
}

// listWorlds → GET /api/v1/worlds
func (h *Handler) listWorlds(w http.ResponseWriter, r *http.Request) {
	type worldInfo struct {
		Name         string `json:"name"`
		ChannelCount int    `json:"channelCount"`
	}

	worlds := make([]worldInfo, 0, len(config.WorldOrder))
	for _, world := range config.WorldOrder {
		worlds = append(worlds, worldInfo{Name: string(world), ChannelCount: config.ChannelCount(world)})
	}
	WriteJSON(w, http.StatusOK, worlds)
}

// worldLatency → GET /api/v1/{world}/latency
func (h *Handler) worldLatency(w http.ResponseWriter, r *http.Request) {
	world, ok := parseWorld(w, r)
	if !ok {
		return
	}

	WriteJSON(w, http.StatusOK, obj{"world": world, "channels": h.store.GetAllLatest(world)})
}

// channelLatency → GET /api/v1/{world}/{channel}/latency
func (h *Handler) channelLatency(w http.ResponseWriter, r *http.Request) {
	world, channel, ok := parseChannel(w, r)
	if !ok {
		return
	}

	reading, ok := h.store.GetLatest(world, channel)
	if !ok {
		WriteJSON(w, http.StatusNotFound, obj{"error": "No data yet"})
		return
	}

	WriteJSON(w, http.StatusOK, obj{
		"world":     world,
		"channel":   channel,
		"latencyMs": reading.LatencyMs,
		"timestamp": reading.Timestamp,
	})
}

// channelAverage → GET /api/v1/{world}/{channel}/latency/average
func (h *Handler) channelAverage(w http.ResponseWriter, r *http.Request) {
	world, channel, ok := parseChannel(w, r)
	if !ok {
		return
	}

	avg, count, err := h.store.GetAverage(r.Context(), world, channel, time.Hour)
	if err != nil {
		log.Printf("Average query failed: %v", err)
		WriteJSON(w, http.StatusInternalServerError, obj{"error": "Query failed"})
		return
	}
	if count == 0 {
		WriteJSON(w, http.StatusNotFound, obj{"error": "No data yet"})
		return
	}

	WriteJSON(w, http.StatusOK, obj{
		"world":       world,
		"channel":     channel,
		"averageMs":   avg,
		"sampleCount": count,
	})
}

// channelHistory → GET /api/v1/{world}/{channel}/latency/history
func (h *Handler) channelHistory(w http.ResponseWriter, r *http.Request) {
	world, channel, ok := parseChannel(w, r)
	if !ok {
		return
	}

	points, err := h.store.GetHistory(r.Context(), world, channel, 24*time.Hour)
	if err != nil {
		log.Printf("History query failed: %v", err)
		WriteJSON(w, http.StatusInternalServerError, obj{"error": "Query failed"})
		return
	}

	WriteJSON(w, http.StatusOK, obj{"world": world, "channel": channel, "dataPoints": points})
}

// parseWorld reads the {world} path parameter. If it names no known world it
// writes a 404 and returns ok=false, so callers can simply return.
func parseWorld(w http.ResponseWriter, r *http.Request) (config.World, bool) {
	world, ok := config.TryGetWorld(r.PathValue("world"))
	if !ok {
		WriteJSON(w, http.StatusNotFound, obj{"error": "World not found"})
	}
	return world, ok
}

// parseChannel reads and validates the {world} and {channel} path
// parameters. On any problem it writes a 404 and returns ok=false.
func parseChannel(w http.ResponseWriter, r *http.Request) (config.World, int, bool) {
	world, ok := parseWorld(w, r)
	if !ok {
		return "", 0, false
	}
	channel, err := strconv.Atoi(r.PathValue("channel"))
	if err != nil || channel < 1 || channel > config.ChannelCount(world) {
		WriteJSON(w, http.StatusNotFound, obj{"error": "Channel not found"})
		return "", 0, false
	}
	return world, channel, true
}
