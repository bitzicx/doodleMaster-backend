package game

import (
	"errors"
	"log"
	"math/rand"
	"sync"
)

func GenerateRoomId() string {
	const charset = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

	result := make([]byte, 5)

	for i := range result {
		result[i] = charset[rand.Intn(len(charset))]
	}

	return string(result)

}

type GameManager struct {
	Rooms map[string]*Room

	mu sync.RWMutex
}

// creating newGame manager when the server stars
func NewGameManager() *GameManager {
	return &GameManager{
		Rooms: make(map[string]*Room),
	}
}

const MaxPlayersPerRoom = 8

func (manager *GameManager) FindOrCreateRoom(host string) string {
	manager.mu.Lock()
	defer manager.mu.Unlock()

	// look for a waiting room with space
	for id, room := range manager.Rooms {
		if room.Joinable() {
			return id
		}
	}

	// no room found — create a new one
	roomID := manager.uniqueRoomIDLocked()
	room := NewRoom(roomID, GameTypeClassic, host, manager)
	manager.Rooms[roomID] = room
	go room.Run()

	return roomID
}

// uniqueRoomIDLocked is called while holding the manager lock, so ID
// generation and insertion cannot overwrite another concurrently created room.
func (manager *GameManager) uniqueRoomIDLocked() string {
	for {
		id := GenerateRoomId()
		if _, exists := manager.Rooms[id]; !exists {
			return id
		}
	}
}

func (manager *GameManager) CreateNewRoom(gameType GameType, host string) *Room {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	return manager.createRoomLocked(manager.uniqueRoomIDLocked(), gameType, host)
}

func (manager *GameManager) removeRoom(room *Room) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.Rooms[room.ID()] == room {
		delete(manager.Rooms, room.ID())
	}
}

func (manager *GameManager) DeleteRoom(id string) {
	manager.mu.Lock()
	room := manager.Rooms[id]
	delete(manager.Rooms, id)
	manager.mu.Unlock()
	if room != nil {
		room.Stop()
	}
	log.Printf("Room %s deleted", id)
}

// create new room function
func (manager *GameManager) CreateRoom(id string, gameType GameType, host string) *Room {

	manager.mu.Lock()         //lock before creating
	defer manager.mu.Unlock() // automatically unlock after finishing

	if room, exists := manager.Rooms[id]; exists {
		return room
	}
	return manager.createRoomLocked(id, gameType, host)
}

func (manager *GameManager) createRoomLocked(id string, gameType GameType, host string) *Room {
	room := NewRoom(id, gameType, host, manager)
	manager.Rooms[id] = room
	go room.Run()
	return room
}

func (manager *GameManager) GetRoom(id string) (*Room, error) {

	manager.mu.RLock() // read lock, allowing multiple people to read at once
	defer manager.mu.RUnlock()

	room, exists := manager.Rooms[id]

	if !exists {
		return nil, errors.New("room not found")
	}
	select {
	case <-room.Done():
		return nil, errors.New("room not found")
	default:
	}
	return room, nil
}
