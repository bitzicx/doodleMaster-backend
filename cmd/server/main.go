package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"doodleMaster/internal/game"

	"github.com/gorilla/websocket"
)

// global manager
var manager = game.NewGameManager()

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		originURL, err := url.Parse(origin)
		if err != nil || (originURL.Scheme != "http" && originURL.Scheme != "https") ||
			originURL.Host == "" || originURL.User != nil || originURL.Path != "" ||
			originURL.RawQuery != "" || originURL.Fragment != "" {
			return false
		}
		allowed := os.Getenv("ALLOWED_ORIGINS")
		for _, candidate := range strings.Split(allowed, ",") {
			if strings.TrimSpace(candidate) == originURL.Scheme+"://"+originURL.Host {
				return true
			}
		}
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		return originURL.Host == r.Host && originURL.Scheme == scheme
	},
}

type CreateRoomRequest struct {
	Username string `json:"username"`
	PlayerID string `json:"playerId"`
}

const (
	maxRequestBytes = 64 << 10
	maxMessageBytes = 1 << 20
	writeWait       = 10 * time.Second
	pongWait        = 60 * time.Second
	pingPeriod      = 30 * time.Second
)

func decodeRequest(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("request must contain one JSON object")
	}
	return nil
}

func handleCreateRoom(w http.ResponseWriter, r *http.Request) {

	if r.Method != http.MethodPost {
		http.Error(w, "Method Not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req CreateRoomRequest
	err := decodeRequest(w, r, &req)
	if err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	req.PlayerID = strings.TrimSpace(req.PlayerID)
	if req.Username == "" || req.PlayerID == "" {
		http.Error(w, "username and playerId are required", http.StatusBadRequest)
		return
	}

	roomID := manager.CreateNewRoom(game.GameTypeClassic, req.PlayerID).ID()
	log.Printf("Room %s created successfully created by %s \n", roomID, req.Username)

	w.WriteHeader(http.StatusOK)
	w.Write([]byte(roomID))
}

type JoinRoomRequest struct {
	RoomID   string `json:"roomId"`
	Username string `json:"username"`
	PlayerID string `json:"playerId"`
}

func handleJoinRoom(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req JoinRoomRequest

	if err := decodeRequest(w, r, &req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	req.RoomID = strings.TrimSpace(req.RoomID)
	req.PlayerID = strings.TrimSpace(req.PlayerID)
	if req.RoomID == "" || req.PlayerID == "" {
		http.Error(w, "roomId and playerId are required", http.StatusBadRequest)
		return
	}

	room, err := manager.GetRoom(req.RoomID)
	if err != nil {
		http.Error(w, "Room not found", http.StatusNotFound)
		return
	}

	if !room.CanJoin(req.PlayerID) {
		http.Error(w, "Room is full or unavailable", http.StatusConflict)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Room found"))
}

func handleWebSocket(w http.ResponseWriter, r *http.Request) {
	roomID := strings.TrimSpace(r.URL.Query().Get("roomId"))
	username := strings.TrimSpace(r.URL.Query().Get("username"))
	playerID := strings.TrimSpace(r.URL.Query().Get("playerId"))

	if roomID == "" || username == "" || playerID == "" {
		http.Error(w, "roomId, username, and playerId are required", http.StatusBadRequest)
		return
	}

	room, err := manager.GetRoom(roomID)
	if err != nil {
		http.Error(w, "Room not found", http.StatusNotFound)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("failed to upgrade connection: %v\n", err)
		return
	}

	log.Printf("Player %s connected to room %s\n", username, roomID)

	player := &game.Player{
		ID:       playerID,
		Username: username,
		Conn:     conn,
		Send:     make(chan []byte, 256),
	}

	if !room.AddPlayer(player) {
		conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "room is full or unavailable"),
			time.Now().Add(time.Second))
		conn.Close()
		return
	}

	go writePump(player)
	readPump(player, room) // blocks until disconnect
}

func handleQuickJoin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	var req CreateRoomRequest
	if err := decodeRequest(w, r, &req); err != nil {
		http.Error(w, "Invalid request Body", http.StatusBadRequest)
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	req.PlayerID = strings.TrimSpace(req.PlayerID)
	if req.Username == "" || req.PlayerID == "" {
		http.Error(w, "username and playerId are required", http.StatusBadRequest)
		return
	}

	roomId := manager.FindOrCreateRoom(req.PlayerID)
	log.Printf("Quick Join: Player %s in room %s", req.Username, roomId)
	w.WriteHeader((http.StatusOK))
	w.Write([]byte(roomId))
}

// read from personal inbox and send to phone
func writePump(player *game.Player) {
	defer player.Conn.Close()
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()

	for {
		select {
		case message, ok := <-player.Send:
			if !ok {
				player.Conn.WriteControl(websocket.CloseMessage, []byte{}, time.Now().Add(writeWait))
				return
			}
			player.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := player.Conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}
		case <-ticker.C:
			player.Conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := player.Conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				log.Printf("Ping failed for player %s: %v", player.ID, err)
				return
			}
		}
	}
}

// listen from phone and Broadcast to room member
func readPump(player *game.Player, room *game.Room) {
	defer func() {
		room.RemovePlayer(player)
		player.Conn.Close()
	}()

	player.Conn.SetReadLimit(maxMessageBytes)
	player.Conn.SetReadDeadline(time.Now().Add(pongWait))

	player.Conn.SetPongHandler(func(string) error {
		player.Conn.SetReadDeadline(time.Now().Add(pongWait))
		log.Printf("Pong received from player %s", player.ID)
		return nil
	})

	for {
		_, message, err := player.Conn.ReadMessage()
		if err != nil {
			log.Printf("player %s disconnected: %v", player.ID, err)
			break
		}

		var event game.GameEvent

		// decoding
		err = json.Unmarshal(message, &event)

		if err != nil {
			log.Printf("Invalid JSON event from player %s: %v", player.ID, err)
			return
		}
		switch event.Type {
		case game.EventStartGame:
			room.StartGame(player)
		case game.EventChat:
			payload, ok := event.Payload.(map[string]any)
			if !ok {
				continue
			}
			text, ok := payload["message"].(string)
			if !ok || strings.TrimSpace(text) == "" {
				continue
			}
			if room.IsStarted() {
				room.SubmitGuess(player, text)
			} else {
				room.Relay(player, event)
			}
		case game.EventGuess:
			payload, ok := event.Payload.(map[string]any)
			if !ok {
				continue
			}
			text, ok := payload["text"].(string)
			if ok && strings.TrimSpace(text) != "" {
				room.SubmitGuess(player, text)
			}
		case game.EventDraw, game.EventDrawStream, game.EventUndo, game.EventClear:
			room.Relay(player, event)
		}

	}

}

func main() {

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// endpoint for continuous pings
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})

	http.HandleFunc("/create", handleCreateRoom)
	http.HandleFunc("/quickjoin", handleQuickJoin)
	http.HandleFunc("/join", handleJoinRoom)
	http.HandleFunc("/ws", handleWebSocket)
	log.Printf("server running on port %s", port)
	if err := (&http.Server{Addr: ":" + port, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe(); err != nil {
		log.Fatalf("server failed: %v\n", err)
	}

}
