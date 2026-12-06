package api

import (
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"goprint/config"

	"github.com/gin-gonic/gin"
)

const (
	ipMaxQPS         = config.DefaultRateLimitQPS
	ipWindowDuration = time.Second
	ipBlockDuration  = 10 * time.Second
)

type ipRateState struct {
	windowStart  time.Time
	count        int
	blockedUntil time.Time
}

type requestRateLimiter struct {
	sync.Mutex
	items     map[string]*ipRateState
	lastSweep time.Time
}

var ipRateLimiter = requestRateLimiter{items: map[string]*ipRateState{}}

// IPRateLimit applies the configured per-IP request limit.
func IPRateLimit() gin.HandlerFunc {
	limit := configuredIPRateLimit()
	return func(c *gin.Context) {
		if allowIPRequest(c, limit) {
			c.Next()
		}
	}
}

func configuredIPRateLimit() int {
	if cfg := getConfig(); cfg != nil && cfg.Server.RateLimitQPS > 0 {
		return cfg.Server.RateLimitQPS
	}
	return ipMaxQPS
}

func allowIPRequest(c *gin.Context, limit int) bool {
	ip := c.ClientIP()
	blocked, newlyBlocked := checkAndUpdateIPRate(ip, time.Now(), limit)
	if !blocked && !newlyBlocked {
		return true
	}
	c.Header("Retry-After", strconv.Itoa(int(ipBlockDuration.Seconds())))
	if newlyBlocked {
		log.Printf("[ratelimit] block ip=%s reason=qps_exceeded threshold=%d window=%s", ip, limit, ipWindowDuration)
	} else {
		log.Printf("[ratelimit] reject blocked ip=%s", ip)
	}
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests"})
	return false
}

func checkAndUpdateIPRate(ip string, now time.Time, limit int) (alreadyBlocked bool, newlyBlocked bool) {
	return ipRateLimiter.check(ip, now, limit)
}

func (limiter *requestRateLimiter) check(key string, now time.Time, limit int) (alreadyBlocked bool, newlyBlocked bool) {
	limiter.Lock()
	defer limiter.Unlock()

	if now.Sub(limiter.lastSweep) >= time.Minute {
		for address, entry := range limiter.items {
			if !now.Before(entry.blockedUntil) && now.Sub(entry.windowStart) >= time.Minute {
				delete(limiter.items, address)
			}
		}
		limiter.lastSweep = now
	}

	state, ok := limiter.items[key]
	if !ok {
		limiter.items[key] = &ipRateState{windowStart: now, count: 1}
		return false, false
	}

	if now.Before(state.blockedUntil) {
		return true, false
	}

	if now.Sub(state.windowStart) >= ipWindowDuration {
		state.windowStart = now
		state.count = 0
	}

	state.count++
	if state.count > limit {
		state.blockedUntil = now.Add(ipBlockDuration)
		return false, true
	}

	return false, false
}
