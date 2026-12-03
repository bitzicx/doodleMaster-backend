package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"doodleMaster/internal/game"
	"github.com/gorilla/websocket"
)

func testServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/create", handleCreateRoom)
	mux.HandleFunc("/join", handleJoinRoom)
	mux.HandleFunc("/quickjoin", handleQuickJoin)
	mux.HandleFunc("/ws", handleWebSocket)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func serverRoom(t *testing.T) *game.Room {
	t.Helper()
	room := manager.CreateNewRoom(game.GameTypeClassic, "a-host")
	t.Cleanup(func() { manager.DeleteRoom(room.ID()) })
	return room
}

func socket(t *testing.T, server *httptest.Server, room *game.Room, id string) *websocket.Conn {
	t.Helper()
	query := url.Values{"roomId": {room.ID()}, "username": {id}, "playerId": {id}}
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws?"+query.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	socketEvent(t, conn, game.EventState)
	return conn
}

func socketEvent(t *testing.T, conn *websocket.Conn, want game.EventType) game.GameEvent {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var event game.GameEvent
		if err := conn.ReadJSON(&event); err != nil {
			t.Fatalf("reading %s: %v", want, err)
		}
		if event.Type == want {
			return event
		}
	}
}

func sendEvent(t *testing.T, conn *websocket.Conn, event game.GameEvent) {
	t.Helper()
	if err := conn.WriteJSON(event); err != nil {
		t.Fatal(err)
	}
}

func TestWebSocketRejectsMissingParametersAndUnknownRoom(t *testing.T) {
	for _, test := range []struct {
		path   string
		status int
	}{
		{"/ws", http.StatusBadRequest},
		{"/ws?roomId=missing&username=name&playerId=id", http.StatusNotFound},
	} {
		rr := httptest.NewRecorder()
		handleWebSocket(rr, httptest.NewRequest(http.MethodGet, test.path, nil))
		if rr.Code != test.status {
			t.Fatalf("%s: got %d", test.path, rr.Code)
		}
	}
}

func TestHTTPRejectsInvalidBodies(t *testing.T) {
	valid := `{"username":"name","playerId":"id"}`
	for name, handler := range map[string]http.HandlerFunc{"create": handleCreateRoom, "quickjoin": handleQuickJoin} {
		for _, body := range []string{`{`, `null`, `{"username":"  ","playerId":"id"}`, valid + valid,
			fmt.Sprintf(`{"username":%q,"playerId":"id"}`, strings.Repeat("x", maxRequestBytes))} {
			rr := httptest.NewRecorder()
			handler(rr, httptest.NewRequest(http.MethodPost, "/"+name, strings.NewReader(body)))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("%s accepted an invalid request: %d", name, rr.Code)
			}
		}
	}
}

func TestCreateRoomAndJoinPreflight(t *testing.T) {
	rr := httptest.NewRecorder()
	handleCreateRoom(rr, httptest.NewRequest(http.MethodPost, "/create", strings.NewReader(`{"username":" host ","playerId":" a-host "}`)))
	if rr.Code != http.StatusOK {
		t.Fatalf("create failed: %s", rr.Body.String())
	}
	roomID := rr.Body.String()
	t.Cleanup(func() { manager.DeleteRoom(roomID) })
	room, err := manager.GetRoom(roomID)
	if err != nil || room.ID() != roomID {
		t.Fatal("created room unavailable")
	}
	for i := 0; i < game.MaxPlayersPerRoom; i++ {
		id := fmt.Sprint(i)
		if !room.AddPlayer(&game.Player{ID: id, Username: id, Send: make(chan []byte, 256)}) {
			t.Fatal("join failed")
		}
	}
	for _, test := range []struct {
		id     string
		status int
	}{{"new", http.StatusConflict}, {"0", http.StatusOK}} {
		rr = httptest.NewRecorder()
		handleJoinRoom(rr, httptest.NewRequest(http.MethodPost, "/join", strings.NewReader(fmt.Sprintf(`{"roomId":%q,"playerId":%q}`, roomID, test.id))))
		if rr.Code != test.status {
			t.Fatalf("preflight %s: got %d", test.id, rr.Code)
		}
	}
}

func TestWebSocketDoesNotRelayServerEventsOrLetGuestStart(t *testing.T) {
	server := testServer(t)
	room := serverRoom(t)
	host := socket(t, server, room, "a-host")
	guest := socket(t, server, room, "z-guest")
	sendEvent(t, guest, game.GameEvent{Type: game.EventState, SenderID: "SERVER", Payload: map[string]string{"marker": "forged"}})
	sendEvent(t, guest, game.GameEvent{Type: game.EventStartGame})
	sendEvent(t, guest, game.GameEvent{Type: game.EventChat, SenderID: "fake", Payload: map[string]string{"message": "barrier"}})
	host.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var event game.GameEvent
		if err := host.ReadJSON(&event); err != nil {
			t.Fatal(err)
		}
		payload, _ := event.Payload.(map[string]any)
		if payload["marker"] == "forged" {
			t.Fatal("client forged a server state event")
		}
		if event.Type == game.EventChat {
			if event.SenderID != "z-guest" || payload["message"] != "barrier" {
				t.Fatal("wrong chat sender or payload")
			}
			break
		}
	}
	if room.IsStarted() {
		t.Fatal("guest started the game")
	}
}

func TestWebSocketGameplayAndExplicitGuess(t *testing.T) {
	server := testServer(t)
	room := serverRoom(t)
	host := socket(t, server, room, "a-host")
	guest := socket(t, server, room, "z-guest")
	sendEvent(t, host, game.GameEvent{Type: game.EventStartGame})
	drawerTurn := socketEvent(t, host, game.EventTurnStart)
	guesserTurn := socketEvent(t, guest, game.EventTurnStart)
	word := drawerTurn.Payload.(map[string]any)["word"].(string)
	if word == "" || guesserTurn.Payload.(map[string]any)["word"] != "" {
		t.Fatal("word visibility is incorrect")
	}
	sendEvent(t, host, game.GameEvent{Type: game.EventDraw, Payload: map[string]any{"points": []map[string]float64{{"x": 1, "y": 2}}, "color": "#FF000000", "strokeWidth": 5}})
	draw := socketEvent(t, guest, game.EventDraw)
	if draw.SenderID != "a-host" {
		t.Fatal("incorrect drawing sender")
	}
	sendEvent(t, guest, game.GameEvent{Type: game.EventGuess, Payload: map[string]string{"text": word}})
	end := socketEvent(t, guest, game.EventTurnEnd)
	scores := end.Payload.(map[string]any)["scores"].(map[string]any)
	if scores["a-host"] != float64(1) || scores["z-guest"] != float64(1) {
		t.Fatalf("wrong scores: %v", scores)
	}
}

func TestWebSocketReconnectClosesOldConnection(t *testing.T) {
	server := testServer(t)
	room := serverRoom(t)
	old := socket(t, server, room, "a-host")
	replacement := socket(t, server, room, "a-host")
	old.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := old.ReadMessage(); err == nil {
		t.Fatal("replaced socket remained open")
	}
	sendEvent(t, replacement, game.GameEvent{Type: game.EventChat, Payload: map[string]string{"message": "still here"}})
	socketEvent(t, replacement, game.EventChat)
	if room.PlayerCount() != 1 {
		t.Fatal("old disconnect removed replacement")
	}
	manager.DeleteRoom(room.ID())
	replacement.SetReadDeadline(time.Now().Add(time.Second))
	for {
		if _, _, err := replacement.ReadMessage(); err != nil {
			break
		}
	}
}

func TestWebSocketMessageSizeLimit(t *testing.T) {
	server := testServer(t)
	room := serverRoom(t)
	conn := socket(t, server, room, "a-host")
	data, _ := json.Marshal(game.GameEvent{Type: game.EventChat, Payload: map[string]string{"message": strings.Repeat("x", maxMessageBytes)}})
	// A peer can reject the oversized frame while it is still being written.
	conn.WriteMessage(websocket.TextMessage, data)
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err := conn.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("expected size-limit closure, got %v", err)
	}
}

func TestOriginValidation(t *testing.T) {
	t.Setenv("ALLOWED_ORIGINS", "https://allowed.example")
	for _, test := range []struct {
		origin  string
		allowed bool
	}{
		{"", true}, {"http://example.com", true}, {"https://allowed.example", true},
		{"https://evil.example", false}, {"https://example.com", false},
		{"http://example.com/path", false}, {"http://user@example.com", false}, {"file://example.com", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://example.com/ws", nil)
		r.Header.Set("Origin", test.origin)
		if got := upgrader.CheckOrigin(r); got != test.allowed {
			t.Errorf("origin %q: got %v", test.origin, got)
		}
	}
}

func TestLivePointsArriveBeforeCompletedStroke(t *testing.T) {
	server := testServer(t)
	room := serverRoom(t)
	host := socket(t, server, room, "a-host")
	guest := socket(t, server, room, "z-guest")
	sendEvent(t, host, game.GameEvent{Type: game.EventStartGame})
	socketEvent(t, host, game.EventTurnStart)
	socketEvent(t, guest, game.EventTurnStart)
	for offset := 0; offset < 3; offset++ {
		sendEvent(t, host, game.GameEvent{Type: game.EventDrawStream, Payload: map[string]any{
			"strokeId": "live-stroke", "phase": "points", "offset": offset,
			"points": []map[string]float64{{"x": float64(offset) / 10, "y": 0.2}},
			"color":  "#FF000000", "strokeWidth": 5,
		}})
		// The read must complete before the next batch or any final draw is sent.
		event := socketEvent(t, guest, game.EventDrawStream)
		payload := event.Payload.(map[string]any)
		if event.SenderID != "a-host" || payload["strokeId"] != "live-stroke" || payload["offset"] != float64(offset) {
			t.Fatalf("incorrect streaming payload: %+v", event)
		}
	}
	sendEvent(t, host, game.GameEvent{Type: game.EventDraw, Payload: map[string]any{
		"strokeId": "live-stroke", "points": []map[string]float64{{"x": 0, "y": 0.2}, {"x": 0.1, "y": 0.2}, {"x": 0.2, "y": 0.2}},
		"color": "#FF000000", "strokeWidth": 5,
	}})
	socketEvent(t, guest, game.EventDraw)
	sendEvent(t, host, game.GameEvent{Type: game.EventUndo})
	socketEvent(t, guest, game.EventUndo)
}
