package cups

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	ipp "github.com/phin1x/go-ipp"
)

// Share the transport across all print and polling requests.
var ippHTTPClient = &http.Client{
	Transport: &http.Transport{
		MaxConnsPerHost:     8,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
		// Preserve the default go-ipp TLS behavior for existing IPPS queues.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	},
	Timeout: 2 * time.Minute,
}

// CupsClient CUPS客户端
type CupsClient struct {
	Host     string
	Port     int
	Username string
	UseTLS   bool
}

// NewCupsClient 创建新的CUPS客户端
func NewCupsClient(host string, port int, username string, useTLS bool) *CupsClient {
	if strings.TrimSpace(username) == "" {
		username = "goprint"
	}

	return &CupsClient{
		Host:     host,
		Port:     port,
		Username: username,
		UseTLS:   useTLS,
	}
}

func (c *CupsClient) newIPPClient() *ipp.CUPSClient {
	adapter := ipp.NewHttpAdapter(c.Host, c.Port, c.Username, "", c.UseTLS, ipp.WithHttpClient(ippHTTPClient))
	return ipp.NewCUPSClientWithAdapter(c.Username, adapter)
}

// Connect 连接到CUPS服务
func (c *CupsClient) Connect() error {
	log.Printf("Connecting to CUPS: %s:%d tls=%t\n", c.Host, c.Port, c.UseTLS)
	client := c.newIPPClient()
	_, err := client.GetPrinters([]string{ipp.AttributePrinterName})
	if err != nil {
		return fmt.Errorf("Failed to connect to CUPS: %w", err)
	}

	return nil
}

// GetPrinters 获取所有打印机
func (c *CupsClient) GetPrinters() ([]Printer, error) {
	log.Println("Acquiring printer list...")
	client := c.newIPPClient()

	attributes := []string{
		ipp.AttributePrinterName,
		ipp.AttributePrinterInfo,
		ipp.AttributePrinterLocation,
		ipp.AttributePrinterMakeAndModel,
		ipp.AttributePrinterState,
	}

	printerMap, err := client.GetPrinters(attributes)
	if err != nil {
		return nil, fmt.Errorf("Failed to get CUPS printer list: %w", err)
	}

	printerNames := make([]string, 0, len(printerMap))
	for name := range printerMap {
		printerNames = append(printerNames, name)
	}
	sort.Strings(printerNames)

	printers := make([]Printer, 0, len(printerNames))
	for _, name := range printerNames {
		attrs := printerMap[name]

		printerName := firstStringAttr(attrs, ipp.AttributePrinterName)
		if printerName == "" {
			printerName = name
		}

		printers = append(printers, Printer{
			ID:          printerName,
			Name:        printerName,
			Description: firstStringAttr(attrs, ipp.AttributePrinterInfo),
			Status:      mapPrinterState(attrs[ipp.AttributePrinterState]),
			Model:       firstStringAttr(attrs, ipp.AttributePrinterMakeAndModel),
			Location:    firstStringAttr(attrs, ipp.AttributePrinterLocation),
		})
	}

	return printers, nil
}

// GetPrinterDetails 获取单个打印机的详细信息
func (c *CupsClient) GetPrinterDetails(printerID string) (*Printer, error) {
	return c.GetPrinterDetailsContext(context.Background(), printerID)
}

func (c *CupsClient) GetPrinterDetailsContext(ctx context.Context, printerID string) (*Printer, error) {
	log.Printf("Acquiring details for printer %s\n", printerID)
	client := c.newIPPClient()

	attributes := []string{
		ipp.AttributePrinterName,
		ipp.AttributePrinterInfo,
		ipp.AttributePrinterLocation,
		ipp.AttributePrinterMakeAndModel,
		ipp.AttributePrinterState,
		ipp.AttributePrinterIsAcceptingJobs,
		ipp.AttributePrinterStateReasons,
	}

	printerAttrs, err := client.GetPrinterAttributesContext(ctx, printerID, attributes)
	if err != nil {
		return nil, fmt.Errorf("Failed to get printer attributes: %w", err)
	}

	return &Printer{
		ID:            printerID,
		Name:          firstStringAttr(printerAttrs, ipp.AttributePrinterName),
		Description:   firstStringAttr(printerAttrs, ipp.AttributePrinterInfo),
		Status:        mapPrinterState(printerAttrs[ipp.AttributePrinterState]),
		Model:         firstStringAttr(printerAttrs, ipp.AttributePrinterMakeAndModel),
		Location:      firstStringAttr(printerAttrs, ipp.AttributePrinterLocation),
		AcceptingJobs: printerAcceptingJobs(printerAttrs),
		StateReasons:  printerStateReasons(printerAttrs),
	}, nil
}

func printerAcceptingJobs(attrs ipp.Attributes) *bool {
	for _, attr := range attrs[ipp.AttributePrinterIsAcceptingJobs] {
		if value, ok := attr.Value.(bool); ok {
			return &value
		}
	}
	return nil
}

func printerStateReasons(attrs ipp.Attributes) []string {
	reasons := []string{}
	for _, attr := range attrs[ipp.AttributePrinterStateReasons] {
		if reason, ok := attr.Value.(string); ok && reason != "none" && reason != "" {
			reasons = append(reasons, reason)
		}
	}
	return reasons
}

// GetPrinterStatus 获取打印机状态
func (c *CupsClient) GetPrinterStatus(printerID string) (string, error) {
	log.Printf("Acquiring status for printer %s\n", printerID)
	printer, err := c.GetPrinterDetails(printerID)
	if err != nil {
		return "", err
	}
	return printer.Status, nil
}

// GetPrintJobs 获取打印机上的所有打印任务
func (c *CupsClient) GetPrintJobs(printerID string) ([]PrintJob, error) {
	return c.getPrintJobs(context.Background(), printerID, ipp.JobStateFilterAll)
}

func (c *CupsClient) GetActivePrintJobs(ctx context.Context, printerID string) ([]PrintJob, error) {
	return c.getPrintJobs(ctx, printerID, ipp.JobStateFilterNotCompleted)
}

func (c *CupsClient) getPrintJobs(ctx context.Context, printerID, filter string) ([]PrintJob, error) {
	log.Printf("Acquiring print jobs for printer %s\n", printerID)
	client := c.newIPPClient()

	attributes := []string{
		ipp.AttributeJobID,
		ipp.AttributeJobName,
		ipp.AttributeJobState,
		ipp.AttributeJobStateReason,
		ipp.AttributeJobPrinterURI,
	}

	jobsMap, err := client.GetJobsContext(ctx, printerID, "", filter, false, 0, 0, attributes)
	if err != nil {
		return nil, fmt.Errorf("Failed to get print jobs: %w", err)
	}

	jobs := make([]PrintJob, 0, len(jobsMap))
	for _, attrs := range jobsMap {
		jobID := firstIntAttr(attrs, ipp.AttributeJobID)
		jobName := firstStringAttr(attrs, ipp.AttributeJobName)
		jobStateCode := firstIntAttr(attrs, ipp.AttributeJobState)
		jobReason := firstStringAttr(attrs, ipp.AttributeJobStateReason)
		jobStatus := mapJobStateWithReason(jobStateCode, jobReason)

		jobs = append(jobs, PrintJob{
			ID:        fmt.Sprintf("%d", jobID),
			PrinterID: printerID,
			Title:     jobName,
			Status:    jobStatus,
			Reason:    jobReason,
			RawState:  jobStateCode,
			Progress:  0, // IPP doesn't provide progress directly
		})
	}

	return jobs, nil
}

// GetPrintJobDetails 获取单个打印任务的详细信息
func (c *CupsClient) GetPrintJobDetails(jobID int) (*PrintJob, error) {
	return c.GetPrintJobDetailsContext(context.Background(), jobID)
}

func (c *CupsClient) GetPrintJobDetailsContext(ctx context.Context, jobID int) (*PrintJob, error) {
	log.Printf("Acquiring details for job %d\n", jobID)
	client := c.newIPPClient()

	attributes := []string{
		ipp.AttributeJobID,
		ipp.AttributeJobName,
		ipp.AttributeJobState,
		ipp.AttributeJobStateReason,
		ipp.AttributeJobPrinterURI,
	}

	attrs, err := client.GetJobAttributesContext(ctx, jobID, attributes)
	if err != nil {
		return nil, fmt.Errorf("Failed to get job attributes: %w", err)
	}

	jobName := firstStringAttr(attrs, ipp.AttributeJobName)
	printerURI := firstStringAttr(attrs, ipp.AttributeJobPrinterURI)
	jobStateCode := firstIntAttr(attrs, ipp.AttributeJobState)
	jobReason := firstStringAttr(attrs, ipp.AttributeJobStateReason)
	jobStatus := mapJobStateWithReason(jobStateCode, jobReason)

	return &PrintJob{
		ID:        fmt.Sprintf("%d", jobID),
		PrinterID: extractPrinterNameFromURI(printerURI),
		Title:     jobName,
		Status:    jobStatus,
		Reason:    jobReason,
		RawState:  jobStateCode,
		Progress:  0,
	}, nil
}

// SubmitJob 提交打印任务
func (c *CupsClient) SubmitJob(printerID string, filePath string, opts PrintOptions) (string, error) {
	log.Printf("Submitting print job to printer %s: %s\n", printerID, filePath)
	client := c.newIPPClient()

	fileStats, err := os.Stat(filePath)
	if err != nil {
		return "", fmt.Errorf("Failed to stat file: %w", err)
	}

	document, err := os.Open(filePath)
	if err != nil {
		return "", fmt.Errorf("Failed to open file: %w", err)
	}
	defer document.Close()

	jobAttributes := map[string]any{}
	if opts.Copies > 0 {
		jobAttributes[ipp.AttributeCopies] = opts.Copies
	}
	if strings.TrimSpace(opts.Sides) != "" {
		jobAttributes[ipp.AttributeSides] = opts.Sides
	}

	title := opts.Title
	if title == "" {
		title = filepath.Base(filePath)
	}
	jobID, err := client.PrintJob(ipp.Document{
		Document: document,
		Name:     title,
		Size:     int(fileStats.Size()),
		MimeType: detectMimeType(filePath),
	}, printerID, jobAttributes)
	if err != nil {
		return "", fmt.Errorf("Failed to submit print job: %w", err)
	}

	return fmt.Sprintf("%d", jobID), nil
}

func detectMimeType(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".pdf":
		return "application/pdf"
	case ".txt":
		return "text/plain"
	case ".ps":
		return ipp.MimeTypePostscript
	default:
		return ipp.MimeTypeOctetStream
	}
}

// CancelJob 取消打印任务
func (c *CupsClient) CancelJob(jobID string) error {
	log.Printf("Canceling print job %s\n", jobID)
	client := c.newIPPClient()

	id, err := strconv.Atoi(strings.TrimSpace(jobID))
	if err != nil || id <= 0 {
		return fmt.Errorf("invalid job id: %s", jobID)
	}

	if err := client.CancelJob(id, false); err != nil {
		return fmt.Errorf("failed to cancel print job %d: %w", id, err)
	}

	return nil
}

func firstStringAttr(attrs ipp.Attributes, key string) string {
	values, ok := attrs[key]
	if !ok || len(values) == 0 {
		return ""
	}

	if value, ok := values[0].Value.(string); ok {
		return value
	}

	return fmt.Sprintf("%v", values[0].Value)
}

func mapPrinterState(values []ipp.Attribute) string {
	if len(values) == 0 {
		return "unknown"
	}

	var state int8

	switch v := values[0].Value.(type) {
	case int8:
		state = v
	case int16:
		state = int8(v)
	case int:
		state = int8(v)
	default:
		return fmt.Sprintf("%v", values[0].Value)
	}

	switch state {
	case ipp.PrinterStateIdle:
		return "idle"
	case ipp.PrinterStateProcessing:
		return "processing"
	case ipp.PrinterStateStopped:
		return "stopped"
	default:
		return "unknown"
	}
}

// firstIntAttr 获取属性中的第一个整数值
func firstIntAttr(attrs ipp.Attributes, key string) int {
	values, ok := attrs[key]
	if !ok || len(values) == 0 {
		return 0
	}

	switch v := values[0].Value.(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	default:
		return 0
	}
}

// mapJobState 将IPP任务状态代码映射为字符串
func mapJobStateWithReason(state int, reason string) string {
	if strings.Contains(reason, "job-canceled") {
		return "cancelled"
	}
	if strings.Contains(reason, "job-completed-successfully") {
		return "completed"
	}

	switch state {
	case int(ipp.JobStatePending):
		return "pending"
	case int(ipp.JobStateHeld):
		return "held"
	case int(ipp.JobStateProcessing):
		return "processing"
	case int(ipp.JobStateStopped):
		return "stopped"
	case int(ipp.JobStateCanceled):
		return "cancelled"
	case int(ipp.JobStateAborted):
		return "aborted"
	case int(ipp.JobStateCompleted):
		return "completed"
	default:
		return "unknown"
	}
}

// extractPrinterNameFromURI 从打印机URI中提取打印机名称
func extractPrinterNameFromURI(uri string) string {
	// URI format: ipp://localhost/printers/printer-name
	if uri == "" {
		return ""
	}
	if parsed, err := url.Parse(uri); err == nil {
		return filepath.Base(parsed.Path)
	}
	return ""
}
