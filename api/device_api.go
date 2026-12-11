package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"

	"strconv"
	"time"

	"goprint/config"

	"github.com/gin-gonic/gin"
)

const deviceMaxQPS = 20

func registerDeviceRoutes(router *gin.Engine, cfg *config.Config) {
	if cfg == nil || !cfg.DeviceAPI.Enabled {
		return
	}
	d := cfg.DeviceAPI
	keyHash, err := hex.DecodeString(d.KeySHA256)
	if err != nil || len(keyHash) != sha256.Size || len(d.Printers) == 0 {
		return
	}
	// Valid credentials share the configured terminal's bucket across its printer routes.
	// Unauthenticated attempts stay subject to the same IP limit as public traffic.
	deviceLimit := requestRateLimiter{items: map[string]*ipRateState{}}
	ipLimit := configuredIPRateLimit()
	g := router.Group("/api/device/v1", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		keys := c.Request.Header.Values("X-Printer-Device-Key")
		valid := false
		if len(keys) == 1 && len(keys[0]) > 0 && len(keys[0]) <= 256 {
			hash := sha256.Sum256([]byte(keys[0]))
			valid = subtle.ConstantTimeCompare(hash[:], keyHash) == 1
		}
		if !valid {
			if allowIPRequest(c, ipLimit) {
				deviceError(c, http.StatusUnauthorized, "invalid_device_key")
			}
			return
		}
		blocked, newlyBlocked := deviceLimit.check(d.DeviceID, time.Now(), deviceMaxQPS)
		if blocked || newlyBlocked {
			c.Header("Retry-After", strconv.Itoa(int(ipBlockDuration.Seconds())))
			deviceError(c, http.StatusTooManyRequests, "rate_limited")
			return
		}
		c.Next()
	})
	g.GET("/printers", func(c *gin.Context) {
		type entry struct {
			config.DevicePrinter
			Duplex deviceDuplexSummary `json:"duplex"`
		}
		summaries := deviceDuplexSummaries(d.Printers)
		printers := make([]entry, 0, len(d.Printers))
		for _, p := range d.Printers {
			printers = append(printers, entry{p, summaries[p.ID]})
		}
		c.JSON(http.StatusOK, gin.H{
			"default_printer_id": d.Printers[0].ID, "printers": printers,
			"capabilities": gin.H{"cancel_job": true, "reports": true, "duplex_actions": true},
		})
	})
	printers := g.Group("/printers/:id", devicePrinterAccess(d.Printers))
	registerDevicePrinterRoutes(printers)
	registerDeviceDuplexRoutes(printers, d)
	registerDeviceCancelRoutes(printers, d)
	registerDeviceReportRoutes(printers, cfg)
}

func devicePrinterAccess(printers []config.DevicePrinter) gin.HandlerFunc {
	return func(c *gin.Context) {
		for _, printer := range printers {
			if printer.ID == c.Param("id") {
				c.Next()
				return
			}
		}
		deviceError(c, http.StatusForbidden, "printer_not_authorized")
	}
}

func deviceError(c *gin.Context, status int, code string) {
	c.AbortWithStatusJSON(status, gin.H{"error": code})
}
