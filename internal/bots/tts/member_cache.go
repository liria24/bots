package tts

import (
	"iter"
	"sync"

	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

// botFlagMemberCache implements cache.MemberCache while retaining only bot user IDs per guild.
// It avoids keeping full discord.Member structs for every guild member in heap memory.
type botFlagMemberCache struct {
	mu   sync.RWMutex
	bots map[snowflake.ID]map[snowflake.ID]struct{}
}

var _ cache.MemberCache = (*botFlagMemberCache)(nil)

func newBotFlagMemberCache() *botFlagMemberCache {
	return &botFlagMemberCache{
		bots: make(map[snowflake.ID]map[snowflake.ID]struct{}),
	}
}

func (c *botFlagMemberCache) MemberCache() cache.GroupedCache[discord.Member] {
	return nil
}

func (c *botFlagMemberCache) Member(guildID snowflake.ID, userID snowflake.ID) (discord.Member, bool) {
	c.mu.RLock()
	_, ok := c.bots[guildID][userID]
	c.mu.RUnlock()
	if !ok {
		return discord.Member{}, false
	}
	return discord.Member{
		GuildID: guildID,
		User: discord.User{
			ID:  userID,
			Bot: true,
		},
	}, true
}

func (c *botFlagMemberCache) Members(guildID snowflake.ID) iter.Seq[discord.Member] {
	c.mu.RLock()
	ids := make([]snowflake.ID, 0, len(c.bots[guildID]))
	for uid := range c.bots[guildID] {
		ids = append(ids, uid)
	}
	c.mu.RUnlock()

	return func(yield func(discord.Member) bool) {
		for _, uid := range ids {
			if !yield(discord.Member{
				GuildID: guildID,
				User: discord.User{
					ID:  uid,
					Bot: true,
				},
			}) {
				return
			}
		}
	}
}

func (c *botFlagMemberCache) MembersAllLen() int {
	c.mu.RLock()
	total := 0
	for _, m := range c.bots {
		total += len(m)
	}
	c.mu.RUnlock()
	return total
}

func (c *botFlagMemberCache) MembersLen(guildID snowflake.ID) int {
	c.mu.RLock()
	n := len(c.bots[guildID])
	c.mu.RUnlock()
	return n
}

func (c *botFlagMemberCache) AddMember(member discord.Member) {
	if member.GuildID == 0 || member.User.ID == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if member.User.Bot {
		gm := c.bots[member.GuildID]
		if gm == nil {
			gm = make(map[snowflake.ID]struct{})
			c.bots[member.GuildID] = gm
		}
		gm[member.User.ID] = struct{}{}
		return
	}
	if gm := c.bots[member.GuildID]; gm != nil {
		delete(gm, member.User.ID)
		if len(gm) == 0 {
			delete(c.bots, member.GuildID)
		}
	}
}

func (c *botFlagMemberCache) RemoveMember(guildID snowflake.ID, userID snowflake.ID) (discord.Member, bool) {
	c.mu.Lock()
	gm := c.bots[guildID]
	_, ok := gm[userID]
	if ok {
		delete(gm, userID)
		if len(gm) == 0 {
			delete(c.bots, guildID)
		}
	}
	c.mu.Unlock()
	if !ok {
		return discord.Member{}, false
	}
	return discord.Member{
		GuildID: guildID,
		User: discord.User{
			ID:  userID,
			Bot: true,
		},
	}, true
}

func (c *botFlagMemberCache) RemoveMembersByGuildID(guildID snowflake.ID) {
	c.mu.Lock()
	delete(c.bots, guildID)
	c.mu.Unlock()
}
