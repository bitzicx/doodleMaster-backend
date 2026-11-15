package game

import (
	"encoding/json"
	"log"
	"sync"
)

type GuessEvent struct {
	PlayerID string
	Text     string
}

type Room struct {
	State BaseRoom

	Join         chan *Player
	Leave        chan *Player
	Broadcast    chan BroadcastData
	Guess        chan GuessEvent
	manager      *GameManager
	done         chan struct{}
	mu           sync.RWMutex
	gameStarted  bool
	pendingJoins int
}

func (r *Room) BroadcastState() {
	r.mu.RLock()
	state := r.stateSnapshotLocked()
	r.mu.RUnlock()

	event := GameEvent{
		Type:    EventState,
		Payload: state,
	}

	eventBytes, err := json.Marshal(event)
	if err != nil {
		log.Println("Error crushing JSON: ", err)
		return
	}

	r.Broadcast <- BroadcastData{
		SenderID: "SERVER",
		Payload:  eventBytes,
	}
}

func (r *Room) stateSnapshotLocked() BaseRoom {
	state := r.State
	state.Players = make(map[string]*Player, len(r.State.Players))
	for id, player := range r.State.Players {
		state.Players[id] = &Player{ID: player.ID, Username: player.Username, Score: player.Score}
	}
	state.Scores = make(map[string]int, len(r.State.Scores))
	for id, score := range r.State.Scores {
		state.Scores[id] = score
	}
	state.GuessedBy = make(map[string]bool, len(r.State.GuessedBy))
	for id, guessed := range r.State.GuessedBy {
		state.GuessedBy[id] = guessed
	}
	state.TurnOrder = append([]string(nil), r.State.TurnOrder...)
	return state
}

func (r *Room) Status() RoomStatus {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.State.Status
}

func (r *Room) ID() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.State.ID
}

func (r *Room) PlayerCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.State.Players)
}

func (r *Room) CanJoin(playerID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, exists := r.State.Players[playerID]
	if exists {
		return true
	}
	if r.State.Status != StatusWaiting || len(r.State.Players)+r.pendingJoins >= MaxPlayersPerRoom {
		return false
	}
	r.pendingJoins++
	return true
}

func (r *Room) TryStart() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gameStarted || r.State.Status != StatusWaiting {
		return false
	}
	r.gameStarted = true
	r.State.Status = StatusStarted
	return true
}

func (r *Room) Player(playerID string) (*Player, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	player, ok := r.State.Players[playerID]
	return player, ok
}

func (r *Room) IsStarted() bool {
	return r.Status() == StatusStarted
}

func NewRoom(id string, gameType GameType, host string, manager *GameManager) *Room {
	return &Room{
		State: BaseRoom{
			ID:        id,
			Type:      gameType,
			Host:      host,
			Status:    StatusWaiting,
			Players:   make(map[string]*Player),
			GuessedBy: make(map[string]bool),
			Scores:    make(map[string]int),
		},
		Join:      make(chan *Player),
		Leave:     make(chan *Player),
		Broadcast: make(chan BroadcastData, 256),
		Guess:     make(chan GuessEvent, 64),
		manager:   manager,
		done:      make(chan struct{}),
	}
}

func (r *Room) Run() {

	log.Printf("Room %s is now running\n", r.State.ID)

	for {
		select {
		// player joins
		case player := <-r.Join:
			r.mu.Lock()
			if r.pendingJoins > 0 {
				r.pendingJoins--
			}
			if existing, ok := r.State.Players[player.ID]; ok {
				log.Printf("Player %s rejoining - closing old connection", player.Username)
				close(existing.Send)
			}

			r.State.Players[player.ID] = player
			r.State.Scores[player.ID] = 0

			//  game running and they're  new not rejoining
			if r.State.Status == StatusStarted {
				alreadyInOrder := false
				for _, id := range r.State.TurnOrder {
					if id == player.ID {
						alreadyInOrder = true
						break
					}
				}

				if !alreadyInOrder {
					r.State.TurnOrder = append(r.State.TurnOrder, player.ID)
					log.Printf("Added %s to turn order", player.Username)
				}
			}

			r.mu.Unlock()
			r.BroadcastState()

		case player := <-r.Leave:
			r.mu.Lock()
			existing, ok := r.State.Players[player.ID]
			if !ok {
				r.mu.Unlock()
				break // player already removed
			}

			if existing.Conn != player.Conn {
				r.mu.Unlock()
				log.Printf("Ignoring leave for %s - newer connection exists", player.Username)
				break
			}

			delete(r.State.Players, player.ID)
			close(player.Send)
			log.Printf("Player %s left room %s\n", player.Username, r.State.ID)
			empty := len(r.State.Players) == 0
			finished := r.State.Status == StatusFinished
			r.mu.Unlock()
			r.BroadcastState()

			if empty || finished {
				r.manager.DeleteRoom(r.State.ID)
				return
			}

		case data := <-r.Broadcast:
			r.mu.Lock()
			for _, player := range r.State.Players {

				if player.ID == data.SenderID && data.EventType == EventDraw {
					continue
				}

				select {
				case player.Send <- data.Payload:
				default:
					close(player.Send)
					delete(r.State.Players, player.ID)
				}
			}
			r.mu.Unlock()
		}
	}
}
