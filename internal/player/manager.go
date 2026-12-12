package player

import (
	"log/slog"
	"maps"
	"sync"

	"github.com/disgoorg/snowflake/v2"
)

// Manager keeps one player per guild.
type Manager struct {
	voice Voice
	cache PlaybackSource
	log   *slog.Logger

	mu         sync.Mutex
	players    map[snowflake.ID]*Player
	volumes    map[snowflake.ID]int
	volumePath string
}

func NewManager(voice Voice, cache PlaybackSource, log *slog.Logger, volumePath string) (*Manager, error) {
	volumes, err := loadVolumes(volumePath)
	if err != nil {
		return nil, err
	}
	return &Manager{
		voice: voice, cache: cache, log: log, players: make(map[snowflake.ID]*Player),
		volumes: volumes, volumePath: volumePath,
	}, nil
}

func (m *Manager) GetOrCreate(guildID snowflake.ID) *Player {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.players[guildID]; ok && !p.Destroyed() {
		return p
	}
	p := New(guildID, m.voice, m.cache, m.log)
	p.volume = m.volumeLocked(guildID)
	m.players[guildID] = p
	return p
}

func (m *Manager) Get(guildID snowflake.ID) (*Player, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.players[guildID]
	return p, ok
}

func (m *Manager) Remove(guildID snowflake.ID) {
	m.mu.Lock()
	p, ok := m.players[guildID]
	delete(m.players, guildID)
	m.mu.Unlock()
	if ok {
		p.Stop()
	}
}

// Volume returns the guild's saved setting, or the default for a new guild.
func (m *Manager) Volume(guildID snowflake.ID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.volumeLocked(guildID)
}

func (m *Manager) volumeLocked(guildID snowflake.ID) int {
	if percent, ok := m.volumes[guildID]; ok {
		return percent
	}
	return defaultVolume
}

// SetVolume saves the change before applying it to the current player.
func (m *Manager) SetVolume(guildID snowflake.ID, percent int) (int, error) {
	percent = max(0, min(percent, 200))
	m.mu.Lock()
	defer m.mu.Unlock()
	if percent == m.volumeLocked(guildID) {
		return percent, nil
	}

	volumes := maps.Clone(m.volumes)
	volumes[guildID] = percent
	if err := saveVolumes(m.volumePath, volumes); err != nil {
		return 0, err
	}
	m.volumes = volumes
	if p, ok := m.players[guildID]; ok {
		p.setVolume(percent)
	}
	return percent, nil
}
