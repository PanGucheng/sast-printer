package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"goprint/api/pdfutil"
	"goprint/config"
	"goprint/cups"

	"github.com/gin-gonic/gin"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	drivev1 "github.com/larksuite/oapi-sdk-go/v3/service/drive/v1"
	wikiv2 "github.com/larksuite/oapi-sdk-go/v3/service/wiki/v2"
)

const (
	feishuExportPollInterval = 2 * time.Second
	feishuExportMaxPolls     = 60
	feishuExportTimeout      = 110 * time.Second // includes queueing, within the browser preview deadline
)

type feishuDocInfo struct {
	Token    string
	Type     string
	Filename string
}

type feishuExportRequest struct {
	URL string `json:"url"`
}

func feishuExportHTTPStatus(err error) int {
	if errors.Is(err, errSessionExpired) {
		return http.StatusUnauthorized
	}
	var upstream *feishuExportAPIError
	if !errors.As(err, &upstream) {
		return http.StatusServiceUnavailable
	}

	switch upstream.code {
	case 131005: // wiki node not found
		return http.StatusNotFound
	case 1069906: // document deleted
		return http.StatusGone
	case 1069902, 131006: // document permission denied
		return http.StatusForbidden
	case 1069904, 1069905: // invalid export parameter or document token
		return http.StatusBadRequest
	case 1069901, 1069903: // internal error or export task failed
		return http.StatusInternalServerError
	}
	if upstream.status == http.StatusForbidden {
		return http.StatusForbidden
	}
	return http.StatusServiceUnavailable
}

func newFeishuClient(cfg *config.Config, options ...lark.ClientOptionFunc) (*lark.Client, error) {
	appID := strings.TrimSpace(cfg.Auth.Feishu.AppID)
	appSecret := strings.TrimSpace(cfg.Auth.Feishu.AppSecret)
	if appID == "" || appSecret == "" {
		return nil, fmt.Errorf("feishu app_id/app_secret not configured")
	}
	return lark.NewClient(appID, appSecret, options...), nil
}

func extractUserAccessToken(c *gin.Context) string {
	raw, ok := c.Get("auth_token")
	if !ok {
		return ""
	}
	token, ok := raw.(string)
	if !ok {
		return ""
	}
	return token
}

var feishuDocURLRE = regexp.MustCompile(
	`https?://[^/]+\.feishu\.cn/(docx|doc|sheets|bitable|mindnotes)/([A-Za-z0-9_-]+)`)

var feishuWikiURLRE = regexp.MustCompile(
	`https?://[^/]+\.feishu\.cn/wiki/([A-Za-z0-9_-]+)`)

func parseFeishuURL(rawURL string) (docType string, token string, err error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", "", fmt.Errorf("url is empty")
	}

	if m := feishuDocURLRE.FindStringSubmatch(rawURL); m != nil {
		return m[1], m[2], nil
	}
	if m := feishuWikiURLRE.FindStringSubmatch(rawURL); m != nil {
		return "wiki", m[1], nil
	}

	return "", "", fmt.Errorf("unsupported feishu url: %s", rawURL)
}

func resolveWikiNode(ctx context.Context, client *lark.Client, access *feishuExportAccess, nodeToken string) (*feishuDocInfo, error) {
	req := wikiv2.NewGetNodeSpaceReqBuilder().
		Token(nodeToken).
		Build()

	resp, err := callFeishuExport(access, func(opts ...larkcore.RequestOptionFunc) (*wikiv2.GetNodeSpaceResp, error) {
		resp, err := client.Wiki.V2.Space.GetNode(ctx, req, opts...)
		if resp == nil {
			return nil, fmt.Errorf("get wiki node: %w", err)
		}
		return resp, feishuExportResponseError("get wiki node", resp.ApiResp, resp.CodeError, err)
	})
	if err != nil {
		return nil, err
	}
	if resp.Data == nil || resp.Data.Node == nil {
		return nil, fmt.Errorf("wiki get_node returned empty data")
	}

	node := resp.Data.Node
	objToken := ""
	objType := ""
	title := ""

	if node.ObjToken != nil {
		objToken = *node.ObjToken
	}
	if node.ObjType != nil {
		objType = *node.ObjType
	}
	if node.Title != nil {
		title = *node.Title
	}

	if objToken == "" {
		return nil, fmt.Errorf("wiki node has no obj_token (node may be a folder, shortcut, or empty)")
	}

	if node.NodeType != nil && *node.NodeType == "shortcut" {
		if node.OriginNodeToken != nil {
			log.Printf("[feishu-export] following wiki shortcut %s -> %s", nodeToken, *node.OriginNodeToken)
			return resolveWikiNode(ctx, client, access, *node.OriginNodeToken)
		}
	}

	log.Printf("[feishu-export] resolved wiki node %s -> obj_token=%s obj_type=%s title=%s",
		nodeToken, maskSensitive(objToken), objType, title)

	return &feishuDocInfo{
		Token:    objToken,
		Type:     objType,
		Filename: title,
	}, nil
}

func createExportTask(ctx context.Context, client *lark.Client, access *feishuExportAccess, doc *feishuDocInfo) (string, error) {
	task := drivev1.NewExportTaskBuilder().
		FileExtension("pdf").
		Token(doc.Token).
		Type(doc.Type).
		Build()

	req := drivev1.NewCreateExportTaskReqBuilder().
		ExportTask(task).
		Build()

	resp, err := callFeishuExport(access, func(opts ...larkcore.RequestOptionFunc) (*drivev1.CreateExportTaskResp, error) {
		resp, err := client.Drive.V1.ExportTask.Create(ctx, req, opts...)
		if resp == nil {
			return nil, fmt.Errorf("create export task: %w", err)
		}
		return resp, feishuExportResponseError("create export task", resp.ApiResp, resp.CodeError, err)
	})
	if err != nil {
		return "", err
	}
	if resp.Data == nil || resp.Data.Ticket == nil {
		return "", fmt.Errorf("export task create returned empty ticket")
	}

	ticket := *resp.Data.Ticket
	log.Printf("[feishu-export] created export task ticket=%s token=%s type=%s", ticket, maskSensitive(doc.Token), doc.Type)
	return ticket, nil
}

func pollExportTask(ctx context.Context, client *lark.Client, access *feishuExportAccess, ticket string, token string) (string, error) {
	consecutiveFailures := 0
	for i := 0; i < feishuExportMaxPolls; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(feishuExportPollInterval):
			}
		}

		req := drivev1.NewGetExportTaskReqBuilder().Ticket(ticket).Token(token).Build()
		resp, err := callFeishuExport(access, func(opts ...larkcore.RequestOptionFunc) (*drivev1.GetExportTaskResp, error) {
			resp, err := client.Drive.V1.ExportTask.Get(ctx, req, opts...)
			if resp == nil {
				return nil, fmt.Errorf("poll export task: %w", err)
			}
			return resp, feishuExportResponseError("poll export task", resp.ApiResp, resp.CodeError, err)
		})
		if err != nil {
			var upstream *feishuExportAPIError
			consecutiveFailures++
			if errors.As(err, &upstream) && (upstream.status >= 500 || upstream.status == http.StatusTooManyRequests) && consecutiveFailures < 3 {
				continue
			}
			return "", err
		}
		consecutiveFailures = 0
		if resp.Data == nil || resp.Data.Result == nil {
			return "", fmt.Errorf("poll export task returned empty result")
		}

		result := resp.Data.Result
		jobStatus := 1
		if result.JobStatus != nil {
			jobStatus = *result.JobStatus
		}

		log.Printf("[feishu-export] poll %d/%d ticket=%s job_status=%d job_error_msg=%q file_token=%s file_size=%s",
			i+1, feishuExportMaxPolls, ticket, jobStatus,
			stringPtr(result.JobErrorMsg),
			stringPtr(result.FileToken),
			intPtr(result.FileSize),
		)

		switch jobStatus {
		case 0: // success
			if result.FileToken == nil || *result.FileToken == "" {
				return "", fmt.Errorf("export completed but no file_token returned")
			}
			fileToken := *result.FileToken
			log.Printf("[feishu-export] export completed ticket=%s file_token=%s", ticket, fileToken)
			return fileToken, nil

		case 1: // initializing
			continue

		case 2: // processing
			continue

		case 3: // internal error
			errMsg := "internal error"
			if result.JobErrorMsg != nil && *result.JobErrorMsg != "" {
				errMsg = *result.JobErrorMsg
			}
			return "", fmt.Errorf("export failed: %s", errMsg)

		case 107: // document too large
			return "", fmt.Errorf("export failed: document too large to export")

		default:
			return "", fmt.Errorf("export unknown job_status=%d", jobStatus)
		}
	}

	return "", fmt.Errorf("export timed out after %d polls", feishuExportMaxPolls)
}

func stringPtr(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func intPtr(n *int) string {
	if n == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%d", *n)
}

func downloadExportedFile(ctx context.Context, cfg *config.Config, client *lark.Client, access *feishuExportAccess, fileToken string, filename string) (string, error) {
	req := drivev1.NewDownloadExportTaskReqBuilder().
		FileToken(fileToken).
		Build()

	resp, err := callFeishuExport(access, func(opts ...larkcore.RequestOptionFunc) (*drivev1.DownloadExportTaskResp, error) {
		resp, err := client.Drive.V1.ExportTask.Download(ctx, req, opts...)
		if resp == nil {
			return nil, fmt.Errorf("download export: %w", err)
		}
		return resp, feishuDownloadError(resp.ApiResp, resp.CodeError, err)
	})
	if err != nil {
		return "", err
	}
	if resp.File == nil {
		return "", fmt.Errorf("download returned empty file body")
	}

	f, err := os.CreateTemp(tempDir(), "feishu-export-*.pdf")
	if err != nil {
		return "", fmt.Errorf("failed to create output file: %w", err)
	}
	outPath := f.Name()
	defer f.Close()

	if closer, ok := interface{}(resp.File).(io.Closer); ok {
		defer closer.Close()
	}

	maxBytes := cfg.Printing.MaxUploadBytes
	written, err := io.Copy(f, io.LimitReader(resp.File, maxBytes+1))
	if err != nil {
		_ = os.Remove(outPath)
		return "", fmt.Errorf("failed to write downloaded file: %w", err)
	}
	if written > maxBytes {
		_ = os.Remove(outPath)
		return "", fmt.Errorf("exported pdf exceeds configured size limit of %d bytes", maxBytes)
	}

	log.Printf("[feishu-export] downloaded file_token=%s to %s bytes=%d", fileToken, outPath, written)
	return outPath, nil
}

func exportFeishuDocToPDF(ctx context.Context, cfg *config.Config, client *lark.Client, access *feishuExportAccess, rawURL string) (pdfPath string, filename string, err error) {
	ctx, cancel := context.WithTimeout(ctx, feishuExportTimeout)
	defer cancel()

	docType, token, err := parseFeishuURL(rawURL)
	if err != nil {
		return "", "", err
	}

	release, err := acquireQueue(ctx, feishuExportQueue)
	if err != nil {
		return "", "", fmt.Errorf("wait for Feishu export: %w", err)
	}
	defer release()

	doc := &feishuDocInfo{Token: token, Type: docType}

	if docType == "wiki" {
		resolved, resolveErr := resolveWikiNode(ctx, client, access, token)
		if resolveErr != nil {
			return "", "", fmt.Errorf("failed to resolve wiki node: %w", resolveErr)
		}
		doc = resolved
	}

	ticket, err := createExportTask(ctx, client, access, doc)
	if err != nil {
		return "", "", err
	}

	fileToken, err := pollExportTask(ctx, client, access, ticket, doc.Token)
	if err != nil {
		return "", "", err
	}

	pdfPath, err = downloadExportedFile(ctx, cfg, client, access, fileToken, doc.Filename)
	if err != nil {
		return "", "", err
	}

	return pdfPath, doc.Filename, nil
}

// PreviewFeishuDocument handles POST /api/jobs/preview/feishu.
func PreviewFeishuDocument(c *gin.Context) {
	cfg, err := requireConfig()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	started := time.Now()
	log.Printf("[feishu-preview] request start remote=%s content_length=%d", c.ClientIP(), c.Request.ContentLength)
	defer func() {
		log.Printf("[feishu-preview] request finished status=%d duration=%s", c.Writer.Status(), time.Since(started).Round(time.Millisecond))
	}()

	userToken := extractUserAccessToken(c)
	if userToken == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing user access token"})
		return
	}

	var req feishuExportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "invalid request body, expected {\"url\": \"...\"}",
		})
		return
	}

	if strings.TrimSpace(req.URL) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "url is required"})
		return
	}

	client, err := newFeishuUserExportClient(cfg)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	pdfPath, filename, err := exportFeishuDocToPDF(c.Request.Context(), cfg, client, userFeishuExportAccess(c, cfg, userToken), req.URL)
	if err != nil {
		log.Printf("[feishu-export] preview export failed url=%s err=%v", req.URL, err)
		writeFeishuExportError(c, err)
		return
	}
	defer os.Remove(pdfPath)

	if _, err := enforcePDFPageLimit(cfg, pdfPath); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":      "pdf page count exceeds configured limit or cannot be read",
			"error_code": "pdf_page_limit_exceeded",
			"details":    err.Error(),
		})
		return
	}

	previewName := "document.pdf"
	if filename != "" {
		previewName = sanitizeFilename(filename) + ".pdf"
	}

	if user, ok := currentAuthUser(c); ok {
		if id := feishuPreviews.retain(user.OpenID, req.URL, pdfPath, filename); id != "" {
			c.Header(feishuPreviewHeader, id)
		}
	}
	c.Header("Cache-Control", "private, no-store")
	c.Header("Content-Type", "application/pdf")
	c.Header("Content-Disposition", fmt.Sprintf("inline; filename=%q", previewName))
	c.File(pdfPath)
}

// SubmitFeishuPrintJob handles POST /api/jobs/feishu.
func SubmitFeishuPrintJob(c *gin.Context) {
	userToken := extractUserAccessToken(c)
	if userToken == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing user access token"})
		return
	}

	var reqBody struct {
		URL       string `json:"url"`
		PreviewID string `json:"preview_id"`
		PrinterID string `json:"printer_id"`
		Copies    int    `json:"copies"`
		Duplex    bool   `json:"duplex"`
		Collate   *bool  `json:"collate"`
		Nup       int    `json:"nup"`
		Scale     int    `json:"scale"`
		Pages     string `json:"pages"`
	}

	if err := c.ShouldBindJSON(&reqBody); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": "invalid request body",
		})
		return
	}

	if strings.TrimSpace(reqBody.URL) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "url is required"})
		return
	}

	printerID := strings.TrimSpace(reqBody.PrinterID)
	if printerID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "printer_id is required"})
		return
	}

	cfg, cfgErr := requireConfig()
	if cfgErr != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": cfgErr.Error()})
		return
	}
	started := time.Now()
	log.Printf("[feishu-print] request start remote=%s printer=%s content_length=%d", c.ClientIP(), printerID, c.Request.ContentLength)
	defer func() {
		log.Printf("[feishu-print] request finished status=%d duration=%s", c.Writer.Status(), time.Since(started).Round(time.Millisecond))
	}()

	copies := reqBody.Copies
	if copies <= 0 {
		copies = 1
	}
	if !validateCopiesOrRespond(c, cfg, copies) {
		return
	}

	collate := true
	if reqBody.Collate != nil {
		collate = *reqBody.Collate
	}

	nup := reqBody.Nup
	if nup <= 0 {
		nup = 1
	}
	if nup != 1 && !pdfutil.ValidNup(nup) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "nup must be 1, 2, 4, or 6"})
		return
	}

	scalePercent := reqBody.Scale
	if scalePercent <= 0 {
		scalePercent = 100
	}
	if scalePercent < 10 || scalePercent > 400 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "scale must be an integer between 10 and 400"})
		return
	}

	user, _ := currentAuthUser(c)
	pdfPath, docFilename := feishuPreviews.acquire(user.OpenID, reqBody.URL, reqBody.PreviewID)
	if pdfPath == "" {
		client, err := newFeishuUserExportClient(cfg)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		pdfPath, docFilename, err = exportFeishuDocToPDF(c.Request.Context(), cfg, client, userFeishuExportAccess(c, cfg, userToken), reqBody.URL)
		if err != nil {
			log.Printf("[feishu-export] print export failed url=%s err=%v", reqBody.URL, err)
			writeFeishuExportError(c, err)
			return
		}
	}

	defer os.Remove(pdfPath)

	printSourcePath := pdfPath
	releasePreparation, err := acquireQueue(c.Request.Context(), printPreparationQueue)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error":      "print preparation queue is busy or request cancelled",
			"error_code": "print_queue_unavailable",
			"details":    err.Error(),
		})
		return
	}
	defer releasePreparation()

	if _, err := enforcePDFPageLimit(cfg, printSourcePath); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":      "pdf page count exceeds configured limit or cannot be read",
			"error_code": "pdf_page_limit_exceeded",
			"details":    err.Error(),
		})
		return
	}

	pageSelectionCleanup := func() {}
	if strings.TrimSpace(reqBody.Pages) != "" {
		selectedPath, cleanupPages, err := extractPDFPages(printSourcePath, reqBody.Pages)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "failed to extract specified pages",
				"details": err.Error(),
			})
			return
		}
		printSourcePath = selectedPath
		pageSelectionCleanup = cleanupPages
	}
	defer pageSelectionCleanup()

	nupCleanup := func() {}
	if nup > 1 {
		nupPath, cleanupNup, err := applyNupLayout(printSourcePath, nup)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "failed to apply nup layout",
				"details": err.Error(),
			})
			return
		}
		if nupPath != printSourcePath {
			pageSelectionCleanup()
			printSourcePath = nupPath
			nupCleanup = cleanupNup
		}
	}
	defer nupCleanup()

	scaleCleanup := func() {}
	if scalePercent != 100 {
		scaledPath, cleanupScale, err := applyScalePercent(printSourcePath, scalePercent)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "failed to apply page scale",
				"details": err.Error(),
			})
			return
		}
		if scaledPath != printSourcePath {
			printSourcePath = scaledPath
			scaleCleanup = cleanupScale
		}
	}
	defer scaleCleanup()

	printerCfg, err := resolveVisiblePrinter(printerID)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error(), "printer_id": printerID})
		return
	}

	cupsClient, printerName, err := newCupsClientForPrinter(printerCfg)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error(), "printer_id": printerID})
		return
	}

	duplexMode := printerCfg.NormalizedDuplexMode()
	if !reqBody.Duplex {
		duplexMode = "off"
	}
	printPageCount := 0
	if pageCount, countErr := countPDFPages(printSourcePath); countErr == nil {
		printPageCount = pageCount
		if pageCount == 1 {
			duplexMode = "off"
		}
	} else {
		log.Printf("[feishu-print] failed to count pages path=%s err=%v", printSourcePath, countErr)
	}

	if reqBody.Duplex && printerCfg.NormalizedDuplexMode() == "off" {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":      "duplex requested but printer duplex_mode is off",
			"printer_id": printerID,
			"hint":       "set duplex_mode to auto or manual in config.yaml if this printer supports duplex",
		})
		return
	}

	if duplexMode == "manual" {
		// 检测文档方向以确定使用长边还是短边
		duplexEdge := "long-edge"
		if detectedSides, err := chooseAutoDuplexSides(printSourcePath); err == nil {
			duplexEdge = extractDuplexEdge(detectedSides)
		}
		firstPassPath, secondPassPath, cleanup, err := prepareManualDuplexFiles(printSourcePath, printerCfg, duplexEdge)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "failed to prepare manual duplex files",
				"details": err.Error(),
			})
			return
		}
		defer cleanup()

		firstPassToSubmit, err := applyCopiesMode(firstPassPath, copies, collate)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "failed to build first pass copies",
				"details": err.Error(),
			})
			return
		}
		if firstPassToSubmit != firstPassPath {
			defer os.Remove(firstPassToSubmit)
		}

		secondPassToStore, err := applyCopiesMode(secondPassPath, copies, collate)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "failed to build second pass copies",
				"details": err.Error(),
			})
			return
		}

		releasePreparation()
		initialJobID, token, expiresAt, err := submitManualDuplex(c.Request.Context(), cupsClient, printerName, printerID, firstPassToSubmit, secondPassToStore, docFilename, "", printPageCount*copies)
		if err != nil {
			respondManualDuplexSubmitError(c, printerID, err)
			return
		}

		hookURL := fmt.Sprintf("/manual-duplex-hooks/%s/continue", token)

		filename := docFilename
		if filename == "" {
			filename = "feishu_document.pdf"
		}

		c.JSON(http.StatusCreated, gin.H{
			"job_id":                     initialJobID,
			"printer":                    printerID,
			"copies":                     copies,
			"collate":                    collate,
			"status":                     "pending",
			"duplex":                     true,
			"note":                       printerCfg.Note,
			"message":                    "First pass submitted. Use hook_url to print remaining pages.",
			"hook_url":                   hookURL,
			"hook_expires_at":            expiresAt.In(time.Local).Format("2006-01-02 15:04"),
			"hook_extend_window_seconds": manualDuplexExtendWindowSeconds(),
		})

		if user, ok := currentAuthUser(c); ok {
			persistPrintJobToBitable(c, cfg, printJobRecord{
				JobID:          initialJobID,
				PrinterID:      printerID,
				FileName:       filename,
				Status:         "pending_manual_continue",
				Copies:         copies,
				PageCount:      printPageCount,
				Duplex:         true,
				DuplexHook:     hookURL,
				DuplexExpireAt: expiresAt,
				User:           user,
			})

			tracker := initJobStatusPoller(cfg)
			if tracker != nil {
				tracker.AddPendingJobWithStatus(initialJobID, printerID, "pending_manual_continue")
			}
		}
		return
	}

	printPath := printSourcePath
	if duplexMode == "off" && printerCfg.Reverse {
		reversedPath, reverseErr := prepareReversedPDF(printSourcePath)
		if reverseErr != nil {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":   "failed to reverse document for single-side printing",
				"details": reverseErr.Error(),
			})
			return
		}
		if reversedPath != printSourcePath {
			defer os.Remove(reversedPath)
			printPath = reversedPath
		}
	}

	finalPrintPath, err := applyCopiesMode(printPath, copies, collate)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error":   "failed to build copies",
			"details": err.Error(),
		})
		return
	}
	if finalPrintPath != printPath {
		defer os.Remove(finalPrintPath)
	}

	printOpts := cups.PrintOptions{Copies: 1, Collate: collate, Title: printJobTitle(docFilename)}
	if duplexMode == "auto" {
		autoSides, sideErr := chooseAutoDuplexSides(finalPrintPath)
		if sideErr != nil {
			log.Printf("[feishu-print] failed to detect document orientation, fallback to long-edge: %v", sideErr)
			printOpts.Sides = "two-sided-long-edge"
		} else {
			printOpts.Sides = autoSides
		}
	}

	releasePreparation()
	jobID, err := submitToPrinter(c.Request.Context(), cupsClient, printerName, finalPrintPath, printOpts)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error":      "failed to submit print job",
			"printer_id": printerID,
			"details":    err.Error(),
		})
		return
	}

	filename := docFilename
	if filename == "" {
		filename = "feishu_document.pdf"
	}

	c.JSON(http.StatusCreated, gin.H{
		"job_id":  jobID,
		"printer": printerID,
		"copies":  copies,
		"collate": collate,
		"status":  "pending",
		"duplex":  duplexMode != "off",
		"note":    printerCfg.Note,
		"message": "Print job submitted successfully",
	})

	if user, ok := currentAuthUser(c); ok {
		persistPrintJobToBitable(c, cfg, printJobRecord{
			JobID:     jobID,
			PrinterID: printerID,
			FileName:  filename,
			Status:    "pending",
			Copies:    copies,
			PageCount: printPageCount,
			Duplex:    duplexMode != "off",
			User:      user,
		})

		tracker := initJobStatusPoller(cfg)
		if tracker != nil {
			tracker.AddPendingJob(jobID, printerID)
		}
	}
}

func sanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "document"
	}
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, "\\", "_")
	name = strings.ReplaceAll(name, ":", "_")
	name = strings.ReplaceAll(name, "*", "_")
	name = strings.ReplaceAll(name, "?", "_")
	name = strings.ReplaceAll(name, "\"", "_")
	name = strings.ReplaceAll(name, "<", "_")
	name = strings.ReplaceAll(name, ">", "_")
	name = strings.ReplaceAll(name, "|", "_")
	name = strings.Trim(name, ". ")
	if len(name) > 200 {
		name = name[:200]
	}
	return name
}
