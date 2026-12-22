package tts

import (
	"container/list"
	"context"
	"sync"

	ttsui "github.com/liria24/bots/internal/bots/tts/ui"
	"github.com/liria24/bots/internal/platform/store"
)

type userPrefCacheKey struct {
	guildID string
	userID  string
}

const (
	maxGuildSettingsCache = 256
	maxUserPrefsCache     = 1024
)

type guildCacheEntry struct {
	key   string
	value store.TTSGuildSettings
}

type userPrefCacheEntry struct {
	key   userPrefCacheKey
	value *store.TTSUserPref
}

type ttsSettingsCache struct {
	mu                 sync.Mutex
	maxGuilds          int
	maxUsers           int
	guildLRU           *list.List
	guildMap           map[string]*list.Element
	guildInFlight      map[string]int
	guildGen           map[string]uint64
	userLRU            *list.List
	userMap            map[userPrefCacheKey]*list.Element
	userKeyInFlight    map[userPrefCacheKey]int
	userKeyGen         map[userPrefCacheKey]uint64
	userGlobalInFlight map[string]int
	userGlobalGen      map[string]uint64
}

func newTTSSettingsCache() *ttsSettingsCache {
	return newTTSSettingsCacheWithLimits(maxGuildSettingsCache, maxUserPrefsCache)
}

func newTTSSettingsCacheWithLimits(maxGuilds, maxUsers int) *ttsSettingsCache {
	if maxGuilds <= 0 {
		maxGuilds = maxGuildSettingsCache
	}
	if maxUsers <= 0 {
		maxUsers = maxUserPrefsCache
	}
	return &ttsSettingsCache{
		maxGuilds:          maxGuilds,
		maxUsers:           maxUsers,
		guildLRU:           list.New(),
		guildMap:           make(map[string]*list.Element),
		guildInFlight:      make(map[string]int),
		guildGen:           make(map[string]uint64),
		userLRU:            list.New(),
		userMap:            make(map[userPrefCacheKey]*list.Element),
		userKeyInFlight:    make(map[userPrefCacheKey]int),
		userKeyGen:         make(map[userPrefCacheKey]uint64),
		userGlobalInFlight: make(map[string]int),
		userGlobalGen:      make(map[string]uint64),
	}
}

func cloneTTSUserPref(p *store.TTSUserPref) *store.TTSUserPref {
	if p == nil {
		return nil
	}
	cp := *p
	if p.AlphaScale != nil {
		a := *p.AlphaScale
		cp.AlphaScale = &a
	}
	return &cp
}

func (c *ttsSettingsCache) GetGuildSettings(ctx context.Context, st store.TTSConfigStore, guildID string) (store.TTSGuildSettings, error) {
	if c == nil || st == nil {
		return st.GetTTSGuildSettings(ctx, guildID)
	}
	c.mu.Lock()
	if elem, ok := c.guildMap[guildID]; ok {
		c.guildLRU.MoveToFront(elem)
		val := elem.Value.(*guildCacheEntry).value
		c.mu.Unlock()
		return val, nil
	}
	c.guildInFlight[guildID]++
	gen := c.guildGen[guildID]
	c.mu.Unlock()

	loaded, err := st.GetTTSGuildSettings(ctx, guildID)

	c.mu.Lock()
	unchanged := c.guildGen[guildID] == gen
	if n := c.guildInFlight[guildID] - 1; n <= 0 {
		delete(c.guildInFlight, guildID)
		delete(c.guildGen, guildID)
	} else {
		c.guildInFlight[guildID] = n
	}
	if err == nil && unchanged {
		if elem, ok := c.guildMap[guildID]; ok {
			elem.Value.(*guildCacheEntry).value = loaded
			c.guildLRU.MoveToFront(elem)
		} else {
			elem := c.guildLRU.PushFront(&guildCacheEntry{key: guildID, value: loaded})
			c.guildMap[guildID] = elem
			for c.guildLRU.Len() > c.maxGuilds {
				oldest := c.guildLRU.Back()
				if oldest == nil {
					break
				}
				c.guildLRU.Remove(oldest)
				delete(c.guildMap, oldest.Value.(*guildCacheEntry).key)
			}
		}
	}
	c.mu.Unlock()
	return loaded, err
}

func (c *ttsSettingsCache) ResolveUserPref(ctx context.Context, st store.TTSConfigStore, guildID, userID string) (*store.TTSUserPref, error) {
	if c == nil || st == nil {
		return st.ResolveTTSUserPref(ctx, guildID, userID)
	}
	key := userPrefCacheKey{guildID: guildID, userID: userID}
	c.mu.Lock()
	if elem, ok := c.userMap[key]; ok {
		c.userLRU.MoveToFront(elem)
		val := cloneTTSUserPref(elem.Value.(*userPrefCacheEntry).value)
		c.mu.Unlock()
		return val, nil
	}
	c.userKeyInFlight[key]++
	keyGen := c.userKeyGen[key]
	c.userGlobalInFlight[userID]++
	globalGen := c.userGlobalGen[userID]
	c.mu.Unlock()

	loaded, err := st.ResolveTTSUserPref(ctx, guildID, userID)

	c.mu.Lock()
	unchanged := c.userKeyGen[key] == keyGen && c.userGlobalGen[userID] == globalGen
	if n := c.userKeyInFlight[key] - 1; n <= 0 {
		delete(c.userKeyInFlight, key)
		delete(c.userKeyGen, key)
	} else {
		c.userKeyInFlight[key] = n
	}
	if n := c.userGlobalInFlight[userID] - 1; n <= 0 {
		delete(c.userGlobalInFlight, userID)
		delete(c.userGlobalGen, userID)
	} else {
		c.userGlobalInFlight[userID] = n
	}
	if err == nil && unchanged {
		cp := cloneTTSUserPref(loaded)
		if elem, ok := c.userMap[key]; ok {
			elem.Value.(*userPrefCacheEntry).value = cp
			c.userLRU.MoveToFront(elem)
		} else {
			elem := c.userLRU.PushFront(&userPrefCacheEntry{key: key, value: cp})
			c.userMap[key] = elem
			for c.userLRU.Len() > c.maxUsers {
				oldest := c.userLRU.Back()
				if oldest == nil {
					break
				}
				c.userLRU.Remove(oldest)
				delete(c.userMap, oldest.Value.(*userPrefCacheEntry).key)
			}
		}
	}
	c.mu.Unlock()
	return loaded, err
}

func (c *ttsSettingsCache) InvalidateGuild(guildID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if elem, ok := c.guildMap[guildID]; ok {
		c.guildLRU.Remove(elem)
		delete(c.guildMap, guildID)
	}
	if c.guildInFlight[guildID] > 0 {
		c.guildGen[guildID]++
	}
	c.mu.Unlock()
}

func (c *ttsSettingsCache) InvalidateUser(guildID, userID string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if guildID == "" {
		for k, elem := range c.userMap {
			if k.userID == userID {
				c.userLRU.Remove(elem)
				delete(c.userMap, k)
			}
		}
		if c.userGlobalInFlight[userID] > 0 {
			c.userGlobalGen[userID]++
		}
	} else {
		key := userPrefCacheKey{guildID: guildID, userID: userID}
		if elem, ok := c.userMap[key]; ok {
			c.userLRU.Remove(elem)
			delete(c.userMap, key)
		}
		if c.userKeyInFlight[key] > 0 {
			c.userKeyGen[key]++
		}
	}
	c.mu.Unlock()
}

func toGuildSettingsView(cfg store.TTSGuildSettings) ttsui.GuildSettingsView {
	return ttsui.GuildSettingsView{
		DefaultProvider:     cfg.DefaultProvider,
		DefaultVoiceID:      cfg.DefaultVoiceID,
		AutoAssignOpenJTalk: cfg.AutoAssignOpenJTalk,
		StyleID:             cfg.StyleID,
		SpeedScale:          cfg.SpeedScale,
		VolumePercent:       cfg.VolumePercent,
		AutoReadTextInVoice: cfg.AutoReadTextInVoice,
		ReadVCMembersOnly:   cfg.ReadVCMembersOnly,
		AllowMemberDict:     cfg.AllowMemberDict,
	}
}

func toDictEntryViews(entries []store.TTSDictEntry) []ttsui.DictEntryView {
	if len(entries) == 0 {
		return nil
	}
	views := make([]ttsui.DictEntryView, len(entries))
	for i, e := range entries {
		views[i] = ttsui.DictEntryView{
			EntryID:     e.EntryID,
			Pattern:     e.Pattern,
			IsRegex:     e.IsRegex,
			Replacement: e.Replacement,
			Priority:    e.Priority,
		}
	}
	return views
}
