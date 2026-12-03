package game

import (
	"encoding/json"
	"sort"
	"sync"
	"time"
)

const (
	turnDuration     = 40 * time.Second
	turnPause        = 2 * time.Second
	emptyRoomTimeout = 5 * time.Minute
	roundsPerGame    = 3
)

type GuessEvent struct {
	PlayerID string
	Text     string
	turnID   uint64
}

type Room struct {
	State          BaseRoom
	manager        *GameManager
	done           chan struct{}
	playersChanged chan struct{}
	guesses        chan GuessEvent
	mu             sync.RWMutex
	gameStarted    bool
	turnID         uint64
	turnDeadline   time.Time
	// Per-room timing allows deterministic, short integration tests.
	duration    time.Duration
	pause       time.Duration
	idleTimeout time.Duration
}

func NewRoom(id string, gameType GameType, host string, manager *GameManager) *Room {
	return &Room{
		State: BaseRoom{ID: id, Type: gameType, Host: host, Status: StatusWaiting, Features: []string{"draw_stream"},
			Players: make(map[string]*Player), GuessedBy: make(map[string]bool), Scores: make(map[string]int)},
		manager: manager, done: make(chan struct{}), playersChanged: make(chan struct{}, 1),
		guesses: make(chan GuessEvent, 64), duration: turnDuration, pause: turnPause, idleTimeout: emptyRoomTimeout,
	}
}

func (r *Room) Done() <-chan struct{} { return r.done }

func (r *Room) closedLocked() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func closePlayer(player *Player) {
	close(player.Send)
	if player.Conn != nil {
		player.Conn.Close()
	}
}

func (r *Room) stopLocked() {
	if r.closedLocked() {
		return
	}
	close(r.done)
	for id, player := range r.State.Players {
		closePlayer(player)
		delete(r.State.Players, id)
	}
}

func (r *Room) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
}

// Run expires abandoned lobbies and removes stopped rooms from matchmaking.
func (r *Room) Run() {
	defer r.manager.removeRoom(r)
	timer := time.NewTimer(r.idleTimeout)
	defer timer.Stop()
	select {
	case <-r.done:
		return
	case <-timer.C:
		r.mu.Lock()
		if len(r.State.Players) == 0 {
			r.stopLocked()
		}
		r.mu.Unlock()
	}
	<-r.done
}

func (r *Room) Status() RoomStatus { r.mu.RLock(); defer r.mu.RUnlock(); return r.State.Status }
func (r *Room) ID() string         { r.mu.RLock(); defer r.mu.RUnlock(); return r.State.ID }
func (r *Room) PlayerCount() int   { r.mu.RLock(); defer r.mu.RUnlock(); return len(r.State.Players) }

func (r *Room) Joinable() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return !r.closedLocked() && r.State.Status == StatusWaiting && len(r.State.Players) < MaxPlayersPerRoom
}

// CanJoin is a read-only preflight check; AddPlayer always rechecks admission.
func (r *Room) CanJoin(playerID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.canJoinLocked(playerID)
}

func (r *Room) canJoinLocked(playerID string) bool {
	if r.closedLocked() {
		return false
	}
	if r.State.Players[playerID] != nil {
		return true
	}
	if len(r.State.Players) >= MaxPlayersPerRoom {
		return false
	}
	_, participant := r.State.Scores[playerID]
	return r.State.Status == StatusWaiting || participant
}

// AddPlayer checks admission and installs the connection under the same lock.
func (r *Room) AddPlayer(player *Player) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closedLocked() {
		return false
	}
	if !r.canJoinLocked(player.ID) {
		return false
	}
	existing, connected := r.State.Players[player.ID]
	if existing == player {
		return true
	}
	if connected {
		closePlayer(existing)
	}
	player.Score = r.State.Scores[player.ID]
	r.State.Players[player.ID] = player
	r.State.Scores[player.ID] = player.Score
	if r.State.CurrentTurn != "" {
		drawer := r.State.Players[r.State.CurrentTurn]
		if drawer != nil {
			r.sendEventLocked(player, GameEvent{Type: EventTurnStart, Payload: r.turnStartPayloadLocked(player.ID, drawer)})
			if r.State.Players[player.ID] == player {
				r.sendEventLocked(player, GameEvent{Type: EventTimer, Payload: map[string]int{"remaining": r.remainingLocked()}})
			}
		}
	}
	r.notifyPlayersChangedLocked()
	r.broadcastStateLocked()
	return r.State.Players[player.ID] == player
}

func (r *Room) removePlayerLocked(player *Player) {
	if r.State.Players[player.ID] != player {
		return
	}
	delete(r.State.Players, player.ID)
	closePlayer(player)
	if r.State.Host == player.ID {
		ids := make([]string, 0, len(r.State.Players))
		for id := range r.State.Players {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		r.State.Host = ""
		if len(ids) > 0 {
			r.State.Host = ids[0]
		}
	}
	r.notifyPlayersChangedLocked()
	if len(r.State.Players) == 0 {
		r.stopLocked()
	}
}

func (r *Room) RemovePlayer(player *Player) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.State.Players[player.ID] != player {
		return
	}
	r.removePlayerLocked(player)
	r.broadcastStateLocked()
}

func (r *Room) notifyPlayersChangedLocked() {
	select {
	case r.playersChanged <- struct{}{}:
	default:
	}
}

func (r *Room) StartGame(player *Player) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closedLocked() || r.State.Players[player.ID] != player || r.State.Host != player.ID ||
		r.gameStarted || r.State.Status != StatusWaiting || len(r.State.Players) < 2 {
		return false
	}
	r.gameStarted = true
	r.State.Status = StatusStarted
	r.State.StartedAt = time.Now().Unix()
	r.State.TurnOrder = make([]string, 0, len(r.State.Players))
	r.State.Scores = make(map[string]int, len(r.State.Players))
	for id, p := range r.State.Players {
		r.State.TurnOrder = append(r.State.TurnOrder, id)
		r.State.Scores[id] = 0
		p.Score = 0
	}
	sort.Strings(r.State.TurnOrder)
	r.broadcastStateLocked()
	go r.startGameLoop()
	return true
}

// Relay accepts only drawing commands from the current drawer. Server events
// must never be accepted from clients, even when their sender_id is rewritten.
func (r *Room) Relay(player *Player, event GameEvent) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closedLocked() || r.State.Players[player.ID] != player {
		return false
	}
	switch event.Type {
	case EventChat:
		if r.State.Status != StatusWaiting {
			return false
		}
	case EventDraw, EventDrawStream, EventUndo, EventClear:
		if r.State.Status != StatusStarted || r.State.CurrentTurn != player.ID {
			return false
		}
	default:
		return false
	}
	event.SenderID = player.ID
	b, err := json.Marshal(event)
	if err != nil {
		return false
	}
	if r.publishLocked(BroadcastData{EventType: event.Type, SenderID: player.ID, Payload: b}) {
		r.broadcastStateLocked()
	}
	return true
}

func (r *Room) SubmitGuess(player *Player, text string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closedLocked() || r.State.Players[player.ID] != player || r.State.Status != StatusStarted ||
		r.State.CurrentTurn == "" || r.State.CurrentTurn == player.ID {
		return false
	}
	select {
	case r.guesses <- GuessEvent{PlayerID: player.ID, Text: text, turnID: r.turnID}:
		return true
	default:
		return false
	}
}

func (r *Room) IsStarted() bool { return r.Status() == StatusStarted }

func (r *Room) stateSnapshotLocked() BaseRoom {
	state := r.State
	state.Players = make(map[string]*Player, len(r.State.Players))
	for id, p := range r.State.Players {
		state.Players[id] = &Player{ID: p.ID, Username: p.Username, Score: r.State.Scores[id]}
	}
	state.Scores = copyScores(r.State.Scores)
	state.GuessedBy = copyGuessedBy(r.State.GuessedBy)
	state.TurnOrder = append([]string{}, r.State.TurnOrder...)
	state.Features = append([]string{}, r.State.Features...)
	return state
}

func (r *Room) BroadcastState() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.broadcastStateLocked()
}

func (r *Room) broadcastStateLocked() {
	// A slow consumer can be removed while broadcasting; notify survivors of
	// the resulting membership and host change as well.
	for !r.closedLocked() {
		b, err := json.Marshal(GameEvent{Type: EventState, Payload: r.stateSnapshotLocked()})
		if err != nil {
			return
		}
		if !r.publishLocked(BroadcastData{SenderID: "SERVER", Payload: b}) {
			return
		}
	}
}

func (r *Room) publishLocked(data BroadcastData) bool {
	removed := false
	if r.closedLocked() {
		return false
	}
	for _, p := range r.State.Players {
		if p.ID == data.SenderID && (data.EventType == EventDraw || data.EventType == EventDrawStream) {
			continue
		}
		select {
		case p.Send <- data.Payload:
		default:
			r.removePlayerLocked(p)
			removed = true
		}
	}
	return removed
}

func (r *Room) publishEventLocked(event GameEvent) {
	b, err := json.Marshal(event)
	if err != nil {
		return
	}
	if r.publishLocked(BroadcastData{EventType: event.Type, SenderID: "SERVER", Payload: b}) {
		r.broadcastStateLocked()
	}
}

func (r *Room) sendEventLocked(player *Player, event GameEvent) {
	b, err := json.Marshal(event)
	if err != nil {
		return
	}
	select {
	case player.Send <- b:
	default:
		r.removePlayerLocked(player)
	}
}
