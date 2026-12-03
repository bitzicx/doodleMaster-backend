package game

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

func testRoom(t *testing.T) *Room {
	t.Helper()
	room := NewRoom("TEST1", GameTypeClassic, "host", NewGameManager())
	t.Cleanup(room.Stop)
	return room
}

func testPlayer(id string) *Player {
	return &Player{ID: id, Username: id, Send: make(chan []byte, 256)}
}

func joinPlayer(t *testing.T, room *Room, id string) *Player {
	t.Helper()
	p := testPlayer(id)
	if !room.AddPlayer(p) {
		t.Fatalf("joining %s failed", id)
	}
	return p
}

func drainPlayer(p *Player) {
	for {
		select {
		case _, ok := <-p.Send:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

func nextEvent(t *testing.T, p *Player, want EventType) GameEvent {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case data, ok := <-p.Send:
			if !ok {
				t.Fatalf("connection closed waiting for %s", want)
			}
			var event GameEvent
			if err := json.Unmarshal(data, &event); err != nil {
				t.Fatal(err)
			}
			if event.Type == want {
				return event
			}
		case <-timeout.C:
			t.Fatalf("timed out waiting for %s", want)
		}
	}
}

func TestReconnectPreservesScoreAndIgnoresOldConnection(t *testing.T) {
	r := testRoom(t)
	old := joinPlayer(t, r, "host")
	joinPlayer(t, r, "guest")
	r.mu.Lock()
	r.State.Scores[old.ID] = 5
	r.mu.Unlock()
	replacement := joinPlayer(t, r, "host")
	r.RemovePlayer(old)
	r.mu.RLock()
	ok := r.State.Players[old.ID] == replacement && r.State.Scores[old.ID] == 5 && replacement.Score == 5
	r.mu.RUnlock()
	if !ok {
		t.Fatal("reconnect lost the score or old disconnect removed the new connection")
	}
	if r.Relay(old, GameEvent{Type: EventChat, Payload: map[string]string{"message": "stale"}}) {
		t.Fatal("old connection could still send events")
	}
}

func TestConcurrentAdmissionEnforcesCapacity(t *testing.T) {
	r := testRoom(t)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(id int) { defer wg.Done(); r.AddPlayer(testPlayer(fmt.Sprint(id))) }(i)
	}
	wg.Wait()
	if got := r.PlayerCount(); got != MaxPlayersPerRoom {
		t.Fatalf("got %d players", got)
	}
	if r.Joinable() || r.CanJoin("new") {
		t.Fatal("full room advertised capacity")
	}
}

func TestHostTransferAndFinishedRoomCleanup(t *testing.T) {
	r := testRoom(t)
	host := joinPlayer(t, r, "host")
	guest := joinPlayer(t, r, "guest")
	r.mu.Lock()
	r.State.Status = StatusFinished
	r.mu.Unlock()
	r.RemovePlayer(host)
	r.mu.RLock()
	newHost := r.State.Host
	r.mu.RUnlock()
	if newHost != guest.ID {
		t.Fatalf("host was not transferred: %s", newHost)
	}
	select {
	case <-r.Done():
		t.Fatal("room closed with a connected player")
	default:
	}
	r.RemovePlayer(guest)
	select {
	case <-r.Done():
	default:
		t.Fatal("empty room was not stopped")
	}
	if r.AddPlayer(testPlayer("late")) {
		t.Fatal("closed room accepted a player")
	}
}

func TestSlowConsumerIsRemovedAndRoomStops(t *testing.T) {
	r := testRoom(t)
	p := joinPlayer(t, r, "host")
	for len(p.Send) < cap(p.Send) {
		p.Send <- []byte(`{}`)
	}
	r.BroadcastState()
	select {
	case <-r.Done():
	default:
		t.Fatal("room with no live consumers did not stop")
	}
	// Repeated cleanup must not close the channel twice.
	r.RemovePlayer(p)
	r.Stop()
}

func TestAbandonedRoomExpires(t *testing.T) {
	r := testRoom(t)
	r.idleTimeout = time.Millisecond
	exited := make(chan struct{})
	go func() { r.Run(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("abandoned lobby leaked its room loop")
	}
}

func TestDeleteRoomStopsConnectionsAndCannotDeleteReplacement(t *testing.T) {
	gm := NewGameManager()
	r := gm.CreateRoom("SAME", GameTypeClassic, "host")
	p := joinPlayer(t, r, "host")
	gm.DeleteRoom("SAME")
	select {
	case <-r.Done():
	default:
		t.Fatal("deleted room still running")
	}
	for range p.Send {
	} // Closed by DeleteRoom.
	replacement := gm.CreateRoom("SAME", GameTypeClassic, "new")
	t.Cleanup(replacement.Stop)
	gm.removeRoom(r)
	got, err := gm.GetRoom("SAME")
	if err != nil || got != replacement {
		t.Fatal("old room cleanup deleted its replacement")
	}
}

func TestDuplicateRoomCreationDoesNotOverwriteConnections(t *testing.T) {
	gm := NewGameManager()
	first := gm.CreateRoom("SAME", GameTypeClassic, "host")
	t.Cleanup(first.Stop)
	second := gm.CreateRoom("SAME", GameTypeClassic, "other")
	if first != second {
		t.Fatal("duplicate ID overwrote the original room")
	}
}

func TestRelayRejectsForgedEventsAndNonDrawer(t *testing.T) {
	r := testRoom(t)
	host := joinPlayer(t, r, "host")
	guest := joinPlayer(t, r, "guest")
	r.mu.Lock()
	r.State.Status = StatusStarted
	r.State.CurrentTurn = host.ID
	r.mu.Unlock()
	drainPlayer(host)
	drainPlayer(guest)
	for _, typ := range []EventType{EventState, EventTurnStart, EventTurnEnd, EventGameOver, EventTimer, EventCorrectGuess} {
		if r.Relay(host, GameEvent{Type: typ}) {
			t.Fatalf("accepted forged %s", typ)
		}
	}
	for _, typ := range []EventType{EventDraw, EventDrawStream, EventUndo, EventClear} {
		if r.Relay(guest, GameEvent{Type: typ}) {
			t.Fatalf("non-drawer sent %s", typ)
		}
		if !r.Relay(host, GameEvent{Type: typ, SenderID: "fake", Payload: map[string]any{}}) {
			t.Fatalf("drawer could not send %s", typ)
		}
		event := nextEvent(t, guest, typ)
		if event.SenderID != host.ID {
			t.Fatal("sender was not assigned by server")
		}
	}
	if len(host.Send) != 2 {
		t.Fatal("undo and clear must retain their existing echo behavior")
	}
	nextEvent(t, host, EventUndo)
	nextEvent(t, host, EventClear)
}

func TestOnlyHostCanStartWithTwoPlayers(t *testing.T) {
	r := testRoom(t)
	host := joinPlayer(t, r, "host")
	if r.StartGame(host) {
		t.Fatal("single player started a game")
	}
	guest := joinPlayer(t, r, "guest")
	if r.StartGame(guest) {
		t.Fatal("guest started game")
	}
	if !r.StartGame(host) || r.StartGame(host) {
		t.Fatal("game did not start exactly once")
	}
	if r.AddPlayer(testPlayer("outsider")) {
		t.Fatal("new participant joined a running game")
	}
}

func TestFullGameSendsGameOverWithCorrectRounds(t *testing.T) {
	r := testRoom(t)
	r.duration = 10 * time.Millisecond
	r.pause = 0
	host := joinPlayer(t, r, "host")
	guest := joinPlayer(t, r, "guest")
	if !r.StartGame(host) {
		t.Fatal("start failed")
	}
	turns := 0
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case data := <-host.Send:
			var event GameEvent
			if err := json.Unmarshal(data, &event); err != nil {
				t.Fatal(err)
			}
			if event.Type == EventTurnStart {
				turns++
			}
			if event.Type == EventGameOver {
				if turns != 6 {
					t.Fatalf("expected six turns across three rounds, got %d", turns)
				}
				nextEvent(t, host, EventState)
				r.mu.RLock()
				defer r.mu.RUnlock()
				if r.State.Status != StatusFinished || r.State.Round != 3 || r.State.CurrentTurn != "" || r.State.StartedAt == 0 {
					t.Fatal("invalid final state")
				}
				return
			}
		case <-guest.Send: // Consume both sockets so backpressure does not affect the game.
		case <-timeout.C:
			t.Fatal("game never completed")
		}
	}
}

func TestImmediateGuessScoresAndWordRemainsPrivate(t *testing.T) {
	r := testRoom(t)
	r.duration = time.Second
	r.pause = 0
	drawer := joinPlayer(t, r, "a")
	guest := joinPlayer(t, r, "host")
	if !r.StartGame(guest) {
		t.Fatal("start failed")
	}
	drawerEvent := nextEvent(t, drawer, EventTurnStart)
	guestEvent := nextEvent(t, guest, EventTurnStart)
	word := drawerEvent.Payload.(map[string]any)["word"].(string)
	if word == "" || guestEvent.Payload.(map[string]any)["word"] != "" {
		t.Fatal("word disclosure did not match drawer")
	}
	if !r.SubmitGuess(guest, "  "+word+"  ") {
		t.Fatal("immediate guess rejected")
	}
	end := nextEvent(t, guest, EventTurnEnd)
	scores := end.Payload.(map[string]any)["scores"].(map[string]any)
	if scores[drawer.ID] != float64(1) || scores[guest.ID] != float64(1) {
		t.Fatalf("immediate correct guess lost: %v", scores)
	}
}

func TestStaleDuplicateAndDisconnectedGuessesCannotScore(t *testing.T) {
	r := testRoom(t)
	drawer := joinPlayer(t, r, "host")
	guest := joinPlayer(t, r, "guest")
	r.mu.Lock()
	r.State.Status = StatusStarted
	r.State.CurrentTurn = drawer.ID
	r.turnID = 2
	r.turnDeadline = time.Now().Add(time.Second)
	r.mu.Unlock()
	r.processGuess(GuessEvent{PlayerID: guest.ID, Text: "cat", turnID: 1}, drawer.ID, "cat")
	r.processGuess(GuessEvent{PlayerID: "missing", Text: "cat", turnID: 2}, drawer.ID, "cat")
	r.processGuess(GuessEvent{PlayerID: guest.ID, Text: "CAT", turnID: 2}, drawer.ID, "cat")
	r.processGuess(GuessEvent{PlayerID: guest.ID, Text: "cat", turnID: 2}, drawer.ID, "cat")
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.State.Scores[guest.ID] != 1 || r.State.Scores[drawer.ID] != 1 || len(r.State.Scores) != 2 {
		t.Fatalf("invalid scores: %v", r.State.Scores)
	}
}

func TestDrawerDisconnectEndsTurnPromptly(t *testing.T) {
	r := testRoom(t)
	r.duration = time.Minute
	r.pause = time.Minute
	host := joinPlayer(t, r, "host")
	drawer := joinPlayer(t, r, "a")
	if !r.StartGame(host) {
		t.Fatal("start failed")
	}
	nextEvent(t, host, EventTurnStart)
	r.RemovePlayer(drawer)
	nextEvent(t, host, EventTurnEnd)
	r.Stop()
}

func TestReconnectReceivesCurrentTurnWithoutResettingScore(t *testing.T) {
	r := testRoom(t)
	host := joinPlayer(t, r, "host")
	joinPlayer(t, r, "guest")
	r.mu.Lock()
	r.State.Status = StatusStarted
	r.State.CurrentTurn = host.ID
	r.State.CurrentWord = "secret"
	r.State.WordMask = "_ _ _ _ _ _"
	r.turnDeadline = time.Now().Add(30 * time.Second)
	r.State.Scores[host.ID] = 7
	r.mu.Unlock()
	replacement := joinPlayer(t, r, "host")
	event := nextEvent(t, replacement, EventTurnStart)
	payload := event.Payload.(map[string]any)
	if payload["word"] != "secret" || payload["duration"].(float64) <= 0 || replacement.Score != 7 {
		t.Fatal("reconnect did not restore the active turn")
	}
}

func TestRemainingGuesserDisconnectEndsTurn(t *testing.T) {
	r := testRoom(t)
	r.duration = time.Minute
	r.pause = time.Minute
	drawer := joinPlayer(t, r, "a")
	guesser := joinPlayer(t, r, "b")
	host := joinPlayer(t, r, "host")
	if !r.StartGame(host) {
		t.Fatal("start failed")
	}
	event := nextEvent(t, drawer, EventTurnStart)
	word := event.Payload.(map[string]any)["word"].(string)
	if !r.SubmitGuess(guesser, word) {
		t.Fatal("guess failed")
	}
	nextEvent(t, guesser, EventChat)
	r.RemovePlayer(host)
	nextEvent(t, guesser, EventTurnEnd)
}

func TestConcurrentReconnectBroadcastAndStop(t *testing.T) {
	r := testRoom(t)
	joinPlayer(t, r, "host")
	joinPlayer(t, r, "guest")
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := testPlayer("host")
			if r.AddPlayer(p) {
				r.BroadcastState()
				r.RemovePlayer(p)
			}
		}()
	}
	r.Stop()
	wg.Wait()
	if r.PlayerCount() != 0 {
		t.Fatal("stopped room still contains connections")
	}
}
