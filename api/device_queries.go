package api

import (
	"context"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"goprint/config"

	"github.com/gin-gonic/gin"
)

const deviceReadTimeout = 4 * time.Second
const deviceQueuePageSize = 20

type devicePrinterStatus struct {
	Available     bool     `json:"available"`
	State         string   `json:"state"`
	AcceptingJobs *bool    `json:"accepting_jobs"`
	Reasons       []string `json:"reasons"`
}

type deviceQueueJob struct {
	ID                   int    `json:"id"`
	Title                string `json:"title"`
	State                string `json:"state"`
	Reason               string `json:"reason,omitempty"`
	Impressions          *int   `json:"impressions"`
	ImpressionsCompleted *int   `json:"impressions_completed"`
}

type deviceQueuePage struct {
	Available   bool             `json:"available"`
	ActiveCount *int             `json:"active_count"`
	CurrentJob  *deviceQueueJob  `json:"current_job,omitempty"`
	Jobs        []deviceQueueJob `json:"jobs"`
	NextAfterID *int             `json:"next_after_id"`
}

func registerDevicePrinterRoutes(g *gin.RouterGroup) {
	g.GET("/snapshot", func(c *gin.Context) {
		id := c.Param("id")
		ctx, cancel := context.WithTimeout(c.Request.Context(), deviceReadTimeout)
		defer cancel()
		status := make(chan devicePrinterStatus, 1)
		go func() { status <- readDevicePrinterStatus(ctx, id) }()
		queue := readDeviceQueue(ctx, id, 0)
		duplex := deviceDuplexSummaries([]config.DevicePrinter{{ID: id}})[id]
		c.JSON(http.StatusOK, gin.H{
			"printer_id": id, "observed_at": time.Now().UTC(), "status": <-status, "queue": queue,
			"duplex": duplex,
		})
	})
	g.GET("/queue", func(c *gin.Context) {
		afterID := 0
		if raw, exists := c.GetQuery("after_id"); exists {
			parsed, err := strconv.ParseInt(raw, 10, 32)
			if err != nil || parsed < 0 {
				deviceError(c, http.StatusBadRequest, "invalid_after_id")
				return
			}
			afterID = int(parsed)
		}
		id := c.Param("id")
		ctx, cancel := context.WithTimeout(c.Request.Context(), deviceReadTimeout)
		defer cancel()
		page := readDeviceQueue(ctx, id, afterID)
		status := http.StatusOK
		if !page.Available {
			status = http.StatusServiceUnavailable
		}
		c.JSON(status, gin.H{"printer_id": id, "queue": page})
	})
}

func readDevicePrinterStatus(ctx context.Context, id string) devicePrinterStatus {
	unavailable := devicePrinterStatus{State: "unknown", Reasons: []string{}}
	printer, err := resolvePrinter(id)
	if err != nil {
		return unavailable
	}
	client, name, err := newCupsClientForPrinter(printer)
	if err != nil {
		return unavailable
	}
	details, err := client.GetPrinterDetailsContext(ctx, name)
	if err != nil {
		return unavailable
	}
	return devicePrinterStatus{true, details.Status, details.AcceptingJobs, details.StateReasons}
}

func readDeviceQueue(ctx context.Context, id string, afterID int) deviceQueuePage {
	page := deviceQueuePage{Jobs: []deviceQueueJob{}}
	printer, err := resolvePrinter(id)
	if err != nil {
		return page
	}
	client, name, err := newCupsClientForPrinter(printer)
	if err != nil {
		return page
	}
	jobs, err := client.GetActivePrintJobs(ctx, name)
	if err != nil {
		return page
	}
	page.Available = true
	activeCount := 0
	for _, job := range jobs {
		id, err := strconv.Atoi(job.ID)
		if err != nil || id <= 0 || job.RawState < 3 || job.RawState > 6 {
			continue
		}
		activeCount++
		entry := deviceQueueJob{
			ID: id, Title: printJobTitle(job.Title), State: job.IPPState(), Reason: job.Reason,
			Impressions: job.Impressions, ImpressionsCompleted: job.ImpressionsCompleted,
		}
		if job.RawState == 5 || job.RawState == 6 {
			if page.CurrentJob == nil ||
				(entry.State == page.CurrentJob.State && id < page.CurrentJob.ID) ||
				(entry.State == "processing" && page.CurrentJob.State != "processing") {
				page.CurrentJob = &entry
			}
		}
		if id > afterID {
			page.Jobs = append(page.Jobs, entry)
		}
	}
	page.ActiveCount = &activeCount
	sort.Slice(page.Jobs, func(i, j int) bool { return page.Jobs[i].ID < page.Jobs[j].ID })
	if len(page.Jobs) > deviceQueuePageSize {
		last := page.Jobs[deviceQueuePageSize-1].ID
		page.NextAfterID = &last
		page.Jobs = page.Jobs[:deviceQueuePageSize]
	}
	return page
}

func printJobTitle(title string) string {
	if title == "" {
		return ""
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, path.Base(strings.ReplaceAll(title, `\`, "/")))
}
