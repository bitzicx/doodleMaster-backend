package game

import (
	"encoding/json"
	"fmt"
	"log"
	"math/rand"
	"strings"
	"time"
)

func (r *Room) StartGameLoop() {
	r.mu.Lock()
	r.State.TurnOrder = make([]string, 0, len(r.State.Players))
	for id := range r.State.Players {
		r.State.TurnOrder = append(r.State.TurnOrder, id)
		r.State.Scores[id] = 0
	}
	turnOrder := append([]string(nil), r.State.TurnOrder...)
	r.mu.Unlock()

	for round := 0; round < 3; round++ {
		for i, playerID := range turnOrder {
			drawer, ok := r.Player(playerID)
			if !ok {
				continue
			}
			r.mu.Lock()
			r.State.Round = i + 1
			r.mu.Unlock()
			r.runTurn(drawer)
			time.Sleep(2 * time.Second)
		}
	}

	r.mu.Lock()
	r.State.Status = StatusFinished
	r.mu.Unlock()
	r.BroadcastState()
}

func (r *Room) runTurn(drawer *Player) {
	word := doodles[rand.Intn(len(doodles))].Name
	mask := buildMask(word)

	r.mu.Lock()
	r.State.CurrentTurn = drawer.ID
	r.State.CurrentWord = word
	r.State.WordMask = mask
	r.State.GuessedBy = make(map[string]bool)
	nonDrawers := len(r.State.Players) - 1
	r.mu.Unlock()

	r.broadcastTurnStart(drawer, word, mask)
	r.BroadcastState()
	time.Sleep(2 * time.Second)

	for len(r.Guess) > 0 {
		<-r.Guess
	}

	timer := time.NewTimer(40 * time.Second)
	ticker := time.NewTicker(time.Second)
	defer timer.Stop()
	defer ticker.Stop()

	remaining := 40
	for {
		select {
		case <-timer.C:
			r.broadcastTurnEnd(word)
			return
		case <-ticker.C:
			remaining--
			r.broadcastTimer(remaining)
			if _, stillHere := r.Player(drawer.ID); !stillHere {
				log.Printf("Drawer %s left — ending turn early", drawer.Username)
				r.broadcastTurnEnd(word)
				return
			}
		case guess := <-r.Guess:
			if guess.PlayerID == drawer.ID {
				continue
			}

			if !strings.EqualFold(strings.TrimSpace(guess.Text), word) {
				event := GameEvent{
					Type:     EventChat,
					SenderID: guess.PlayerID,
					Payload:  map[string]string{"message": guess.Text},
				}
				b, err := json.Marshal(event)
				if err != nil {
					log.Printf("marshal chat event: %v", err)
					continue
				}
				r.Broadcast <- BroadcastData{EventType: EventChat, SenderID: "SERVER", Payload: b}
				continue
			}

			r.mu.Lock()
			if r.State.GuessedBy[guess.PlayerID] {
				r.mu.Unlock()
				continue
			}
			r.State.GuessedBy[guess.PlayerID] = true
			r.State.Scores[guess.PlayerID]++
			r.State.Scores[drawer.ID]++
			guessedCount := len(r.State.GuessedBy)
			r.mu.Unlock()

			r.broadcastCorrectGuess(guess.PlayerID)
			r.BroadcastState()
			if guessedCount >= nonDrawers {
				r.broadcastTurnEnd(word)
				return
			}
		}
	}
}

func (r *Room) broadcastCorrectGuess(playerID string) {
	player, ok := r.Player(playerID)
	if !ok {
		return
	}
	event := GameEvent{
		Type:     EventChat,
		SenderID: "SERVER",
		Payload:  map[string]string{"message": fmt.Sprintf("%s guessed the word!", player.Username)},
	}
	b, err := json.Marshal(event)
	if err != nil {
		return
	}
	r.Broadcast <- BroadcastData{EventType: EventCorrectGuess, SenderID: "SERVER", Payload: b}
}

func buildMask(word string) string {
	parts := strings.Split(word, "")
	for i, ch := range parts {
		if ch != " " {
			parts[i] = "_"
		}
	}
	return strings.Join(parts, " ")
}

func (r *Room) broadcastTurnStart(drawer *Player, word, mask string) {
	r.mu.RLock()
	players := make([]*Player, 0, len(r.State.Players))
	for _, player := range r.State.Players {
		players = append(players, player)
	}
	r.mu.RUnlock()

	for _, player := range players {
		payload := TurnStartPayload{
			DrawerID: drawer.ID, DrawerName: drawer.Username,
			WordMask: mask, Duration: 40,
		}
		if player.ID == drawer.ID {
			payload.Word = word
		}
		b, err := json.Marshal(GameEvent{Type: EventTurnStart, Payload: payload})
		if err != nil {
			continue
		}
		r.sendToPlayer(player, b)
	}
}

func (r *Room) sendToPlayer(player *Player, message []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.State.Players[player.ID]
	if !ok || current.Conn != player.Conn {
		return
	}
	select {
	case current.Send <- message:
	default:
	}
}

func (r *Room) broadcastTurnEnd(word string) {
	r.mu.RLock()
	scores := copyScores(r.State.Scores)
	guessedBy := copyGuessedBy(r.State.GuessedBy)
	r.mu.RUnlock()
	b, err := json.Marshal(GameEvent{
		Type:    EventTurnEnd,
		Payload: TurnEndPayload{Word: word, Scores: scores, GuessedBy: guessedBy},
	})
	if err != nil {
		return
	}
	r.Broadcast <- BroadcastData{EventType: EventTurnEnd, SenderID: "SERVER", Payload: b}
}

func (r *Room) broadcastGameOver() {
	r.mu.RLock()
	scores := copyScores(r.State.Scores)
	roomID := r.State.ID
	r.mu.RUnlock()
	b, err := json.Marshal(GameEvent{Type: EventGameOver, Payload: scores})
	if err != nil {
		return
	}
	r.Broadcast <- BroadcastData{EventType: EventGameOver, SenderID: "SERVER", Payload: b}
	log.Printf("Room %s game over. Scores: %v", roomID, scores)
}

func copyScores(scores map[string]int) map[string]int {
	result := make(map[string]int, len(scores))
	for id, score := range scores {
		result[id] = score
	}
	return result
}

func copyGuessedBy(guessedBy map[string]bool) map[string]bool {
	result := make(map[string]bool, len(guessedBy))
	for id, guessed := range guessedBy {
		result[id] = guessed
	}
	return result
}

func (r *Room) broadcastTimer(remaining int) {
	b, err := json.Marshal(GameEvent{
		Type: EventTimer, Payload: map[string]int{"remaining": remaining},
	})
	if err != nil {
		return
	}
	r.Broadcast <- BroadcastData{EventType: EventTimer, SenderID: "SERVER", Payload: b}
}
