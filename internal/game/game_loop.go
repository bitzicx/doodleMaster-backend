package game

import (
	"fmt"
	"math/rand"
	"strings"
	"time"
)

func (r *Room) startGameLoop() {
	r.mu.RLock()
	turnOrder := append([]string(nil), r.State.TurnOrder...)
	r.mu.RUnlock()
	for round := 1; round <= roundsPerGame; round++ {
		r.mu.Lock()
		if r.closedLocked() {
			r.mu.Unlock()
			return
		}
		r.State.Round = round
		r.mu.Unlock()
		for _, playerID := range turnOrder {
			r.runTurn(playerID)
			if !r.wait(r.pause) {
				return
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closedLocked() {
		return
	}
	r.State.Status = StatusFinished
	r.publishEventLocked(GameEvent{Type: EventGameOver, Payload: copyScores(r.State.Scores)})
	r.broadcastStateLocked()
}

func (r *Room) wait(duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-r.done:
		return false
	case <-timer.C:
		return true
	}
}

func (r *Room) runTurn(drawerID string) {
	r.mu.Lock()
	drawer := r.State.Players[drawerID]
	if r.closedLocked() || drawer == nil {
		r.mu.Unlock()
		return
	}
	word := doodles[rand.Intn(len(doodles))].Name
	r.turnID++
	r.State.CurrentTurn = drawer.ID
	r.State.CurrentWord = word
	r.State.WordMask = buildMask(word)
	r.State.GuessedBy = make(map[string]bool)
	r.turnDeadline = time.Now().Add(r.duration)
	for _, player := range r.State.Players {
		r.sendEventLocked(player, GameEvent{Type: EventTurnStart, Payload: r.turnStartPayloadLocked(player.ID, drawer)})
	}
	r.publishEventLocked(GameEvent{Type: EventTimer, Payload: map[string]int{"remaining": r.remainingLocked()}})
	r.broadcastStateLocked()
	r.mu.Unlock()

	timer := time.NewTimer(r.duration)
	ticker := time.NewTicker(time.Second)
	defer timer.Stop()
	defer ticker.Stop()
	defer r.endTurn(word)
	for {
		r.mu.RLock()
		finished := r.closedLocked() || r.turnCompleteLocked(drawerID)
		r.mu.RUnlock()
		if finished {
			return
		}
		select {
		case <-r.done:
			return
		case <-timer.C:
			return
		case <-r.playersChanged: // Re-evaluate the connected guessers and drawer.
		case <-ticker.C:
			r.mu.Lock()
			r.publishEventLocked(GameEvent{Type: EventTimer, Payload: map[string]int{"remaining": r.remainingLocked()}})
			r.mu.Unlock()
		case guess := <-r.guesses:
			r.processGuess(guess, drawerID, word)
		}
	}
}

func (r *Room) remainingLocked() int {
	remaining := int((time.Until(r.turnDeadline) + time.Second - 1) / time.Second)
	if remaining < 0 {
		return 0
	}
	return remaining
}

func (r *Room) turnStartPayloadLocked(playerID string, drawer *Player) TurnStartPayload {
	payload := TurnStartPayload{DrawerID: drawer.ID, DrawerName: drawer.Username,
		WordMask: r.State.WordMask, Duration: r.remainingLocked()}
	if playerID == drawer.ID {
		payload.Word = r.State.CurrentWord
	}
	return payload
}

func (r *Room) turnCompleteLocked(drawerID string) bool {
	if r.State.Players[drawerID] == nil {
		return true
	}
	for id := range r.State.Players {
		if id != drawerID && !r.State.GuessedBy[id] {
			return false
		}
	}
	return true
}

func (r *Room) processGuess(guess GuessEvent, drawerID, word string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	player := r.State.Players[guess.PlayerID]
	if r.closedLocked() || player == nil || guess.turnID != r.turnID || r.State.CurrentTurn != drawerID ||
		guess.PlayerID == drawerID || r.State.GuessedBy[guess.PlayerID] || !time.Now().Before(r.turnDeadline) {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(guess.Text), word) {
		r.publishEventLocked(GameEvent{Type: EventChat, SenderID: guess.PlayerID, Payload: map[string]string{"message": guess.Text}})
		return
	}
	r.State.GuessedBy[guess.PlayerID] = true
	r.State.Scores[guess.PlayerID]++
	r.State.Scores[drawerID]++
	player.Score = r.State.Scores[guess.PlayerID]
	if drawer := r.State.Players[drawerID]; drawer != nil {
		drawer.Score = r.State.Scores[drawerID]
	}
	// The Android client displays correct-guess announcements as chat messages.
	r.publishEventLocked(GameEvent{Type: EventChat, SenderID: "SERVER",
		Payload: map[string]string{"message": fmt.Sprintf("%s guessed the word!", player.Username)}})
	r.broadcastStateLocked()
}

func (r *Room) endTurn(word string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closedLocked() {
		return
	}
	r.publishEventLocked(GameEvent{Type: EventTurnEnd, Payload: TurnEndPayload{
		Word: word, Scores: copyScores(r.State.Scores), GuessedBy: copyGuessedBy(r.State.GuessedBy)}})
	r.State.CurrentTurn = ""
	r.State.CurrentWord = ""
	r.State.WordMask = ""
	r.broadcastStateLocked()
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
