package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudtrail"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/rs/zerolog/log"
)

const (
	maxPollerBatchLines   = 2000
	maxPollerSeenKeys     = 10000
	maxPollerObjectBytes  = 16 << 20 // 16 MiB decompressed cap
	defaultAWSIngestToken = ""
)

type cwLogsFilterAPI interface {
	FilterLogEvents(ctx context.Context, params *cloudwatchlogs.FilterLogEventsInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.FilterLogEventsOutput, error)
}

type s3FlowAPI interface {
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

type cloudTrailLookupAPI interface {
	LookupEvents(ctx context.Context, params *cloudtrail.LookupEventsInput, optFns ...func(*cloudtrail.Options)) (*cloudtrail.LookupEventsOutput, error)
}

// awsNetworkPoller polls VPC Flow Logs (CloudWatch Logs / S3) and CloudTrail
// logs (S3 / LookupEvents API) and forwards batches to the analyzer's bounded
// ingest endpoints.
type awsNetworkPoller struct {
	analyzerURL string
	token       string
	httpClient  *http.Client

	cwClient    cwLogsFilterAPI
	s3Client    s3FlowAPI
	trailClient cloudTrailLookupAPI

	mu                sync.Mutex
	cwStartTimeMs     int64
	trailStartTimeUTC time.Time
	seenS3Keys        map[string]struct{}
}

func newAWSNetworkPoller(analyzerURL, token string, cwClient cwLogsFilterAPI, s3Client s3FlowAPI) *awsNetworkPoller {
	now := time.Now().UTC()
	return &awsNetworkPoller{
		analyzerURL:       strings.TrimRight(strings.TrimSpace(analyzerURL), "/"),
		token:             strings.TrimSpace(token),
		httpClient:        &http.Client{Timeout: 15 * time.Second},
		cwClient:          cwClient,
		s3Client:          s3Client,
		cwStartTimeMs:     now.Add(-5 * time.Minute).UnixMilli(),
		trailStartTimeUTC: now.Add(-5 * time.Minute),
		seenS3Keys:        make(map[string]struct{}),
	}
}

func (c *Collector) startAWSNetworkPollers(ctx context.Context) {
	cwGroup := strings.TrimSpace(os.Getenv("VPC_FLOW_LOGS_GROUP"))
	flowBucket := strings.TrimSpace(os.Getenv("VPC_FLOW_LOGS_S3_BUCKET"))
	flowPrefix := strings.TrimSpace(os.Getenv("VPC_FLOW_LOGS_S3_PREFIX"))
	trailBucket := strings.TrimSpace(os.Getenv("CLOUDTRAIL_S3_BUCKET"))
	trailPrefix := strings.TrimSpace(os.Getenv("CLOUDTRAIL_S3_PREFIX"))
	trailLookupEnabled := strings.EqualFold(strings.TrimSpace(os.Getenv("CLOUDTRAIL_LOOKUP_ENABLED")), "true")

	if cwGroup == "" && flowBucket == "" && trailBucket == "" && !trailLookupEnabled {
		return
	}

	analyzerURL := coalesceEnv("ANALYZER_URL", "CONTROL_PLANE_URL", "http://hetu-analyzer:8081")
	token := coalesceEnv("HETU_API_TOKEN", "CONTROL_PLANE_TOKEN", defaultAWSIngestToken)
	interval := getDurationOrDefault("AWS_POLLER_INTERVAL", 60*time.Second)

	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("aws poller: failed to load default AWS config; skipping live pollers")
		return
	}

	var cwClient cwLogsFilterAPI
	if cwGroup != "" {
		cwClient = cloudwatchlogs.NewFromConfig(cfg)
	}
	var s3Client s3FlowAPI
	if flowBucket != "" || trailBucket != "" {
		s3Client = s3.NewFromConfig(cfg)
	}

	poller := newAWSNetworkPoller(analyzerURL, token, cwClient, s3Client)
	if trailLookupEnabled {
		poller.trailClient = cloudtrail.NewFromConfig(cfg)
	}
	log.Info().
		Str("analyzer", analyzerURL).
		Str("cwGroup", cwGroup).
		Str("flowBucket", flowBucket).
		Str("trailBucket", trailBucket).
		Bool("trailLookup", trailLookupEnabled).
		Dur("interval", interval).
		Msg("aws poller: live VPC Flow Logs / CloudTrail pollers enabled")

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		runTick := func() {
			if cwGroup != "" {
				if _, err := poller.pollVPCFlowLogsCW(ctx, cwGroup); err != nil {
					log.Warn().Err(err).Str("group", cwGroup).Msg("aws poller: CloudWatch flow log poll failed")
				}
			}
			if flowBucket != "" {
				if _, err := poller.pollVPCFlowLogsS3(ctx, flowBucket, flowPrefix); err != nil {
					log.Warn().Err(err).Str("bucket", flowBucket).Msg("aws poller: S3 flow log poll failed")
				}
			}
			if trailBucket != "" {
				if _, err := poller.pollCloudTrailS3(ctx, trailBucket, trailPrefix); err != nil {
					log.Warn().Err(err).Str("bucket", trailBucket).Msg("aws poller: S3 CloudTrail poll failed")
				}
			}
			if trailLookupEnabled {
				if _, err := poller.pollCloudTrailLookupEvents(ctx); err != nil {
					log.Warn().Err(err).Msg("aws poller: CloudTrail LookupEvents poll failed")
				}
			}
		}

		runTick()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runTick()
			}
		}
	}()
}

func coalesceEnv(keys ...string) string {
	for i, k := range keys {
		if i == len(keys)-1 {
			return k
		}
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func (p *awsNetworkPoller) postJSON(ctx context.Context, path string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.analyzerURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode >= 300 {
		log.Warn().Int("status", resp.StatusCode).Str("path", path).Msg("aws poller: analyzer ingest returned non-2xx")
	}
	return nil
}

func (p *awsNetworkPoller) pollVPCFlowLogsCW(ctx context.Context, logGroup string) (int, error) {
	p.mu.Lock()
	startMs := p.cwStartTimeMs
	p.mu.Unlock()

	var nextToken *string
	maxTs := startMs
	lines := make([]string, 0, 128)
	totalForwarded := 0

	for {
		out, err := p.cwClient.FilterLogEvents(ctx, &cloudwatchlogs.FilterLogEventsInput{
			LogGroupName: aws.String(logGroup),
			StartTime:    aws.Int64(startMs),
			NextToken:    nextToken,
			Limit:        aws.Int32(1000),
		})
		if err != nil {
			return totalForwarded, err
		}
		for _, ev := range out.Events {
			if ev.Timestamp != nil && *ev.Timestamp > maxTs {
				maxTs = *ev.Timestamp
			}
			if ev.Message != nil {
				if line := strings.TrimSpace(*ev.Message); line != "" && !strings.HasPrefix(line, "version ") {
					lines = append(lines, line)
				}
			}
			if len(lines) >= maxPollerBatchLines {
				if err := p.postJSON(ctx, "/api/v1/aws/flowlogs/ingest", map[string]any{"lines": lines}); err != nil {
					return totalForwarded, err
				}
				totalForwarded += len(lines)
				lines = lines[:0]
			}
		}
		if out.NextToken == nil || *out.NextToken == "" || (nextToken != nil && *out.NextToken == *nextToken) {
			break
		}
		nextToken = out.NextToken
	}

	if len(lines) > 0 {
		if err := p.postJSON(ctx, "/api/v1/aws/flowlogs/ingest", map[string]any{"lines": lines}); err != nil {
			return totalForwarded, err
		}
		totalForwarded += len(lines)
	}

	if maxTs > startMs {
		p.mu.Lock()
		p.cwStartTimeMs = maxTs + 1
		p.mu.Unlock()
	}
	return totalForwarded, nil
}

func (p *awsNetworkPoller) markKeySeen(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, seen := p.seenS3Keys[key]; seen {
		return false
	}
	if len(p.seenS3Keys) >= maxPollerSeenKeys {
		clear(p.seenS3Keys)
	}
	p.seenS3Keys[key] = struct{}{}
	return true
}

func readS3Body(key string, rc io.ReadCloser) ([]byte, error) {
	defer func() { _ = rc.Close() }()
	var reader io.Reader = rc
	if strings.HasSuffix(strings.ToLower(key), ".gz") {
		gz, err := gzip.NewReader(rc)
		if err != nil {
			return nil, err
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	}
	return io.ReadAll(io.LimitReader(reader, maxPollerObjectBytes))
}

func (p *awsNetworkPoller) pollVPCFlowLogsS3(ctx context.Context, bucket, prefix string) (int, error) {
	out, err := p.s3Client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})
	if err != nil {
		return 0, err
	}

	totalForwarded := 0
	for _, obj := range out.Contents {
		key := aws.ToString(obj.Key)
		if key == "" || !p.markKeySeen("flow:"+bucket+"/"+key) {
			continue
		}
		getOut, err := p.s3Client.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(key),
		})
		if err != nil {
			return totalForwarded, err
		}
		raw, err := readS3Body(key, getOut.Body)
		if err != nil {
			return totalForwarded, err
		}
		lines := make([]string, 0, 128)
		scanner := bufio.NewScanner(bytes.NewReader(raw))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "version ") {
				continue
			}
			lines = append(lines, line)
			if len(lines) >= maxPollerBatchLines {
				if err := p.postJSON(ctx, "/api/v1/aws/flowlogs/ingest", map[string]any{"lines": lines}); err != nil {
					return totalForwarded, err
				}
				totalForwarded += len(lines)
				lines = lines[:0]
			}
		}
		if len(lines) > 0 {
			if err := p.postJSON(ctx, "/api/v1/aws/flowlogs/ingest", map[string]any{"lines": lines}); err != nil {
				return totalForwarded, err
			}
			totalForwarded += len(lines)
		}
	}
	return totalForwarded, nil
}

func (p *awsNetworkPoller) pollCloudTrailS3(ctx context.Context, bucket, prefix string) (int, error) {
	out, err := p.s3Client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
		Prefix: aws.String(prefix),
	})
	if err != nil {
		return 0, err
	}

	totalForwarded := 0
	for _, obj := range out.Contents {
		key := aws.ToString(obj.Key)
		if key == "" || !p.markKeySeen("trail:"+bucket+"/"+key) {
			continue
		}
		getOut, err := p.s3Client.GetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(key),
		})
		if err != nil {
			return totalForwarded, err
		}
		raw, err := readS3Body(key, getOut.Body)
		if err != nil {
			return totalForwarded, err
		}
		var doc struct {
			Records []json.RawMessage `json:"Records"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			log.Warn().Err(err).Str("key", key).Msg("aws poller: invalid CloudTrail JSON object; skipping")
			continue
		}
		for i := 0; i < len(doc.Records); i += maxPollerBatchLines {
			end := i + maxPollerBatchLines
			if end > len(doc.Records) {
				end = len(doc.Records)
			}
			batch := doc.Records[i:end]
			if err := p.postJSON(ctx, "/api/v1/aws/cloudtrail/ingest", map[string]any{"records": batch}); err != nil {
				return totalForwarded, err
			}
			totalForwarded += len(batch)
		}
	}
	return totalForwarded, nil
}

func (p *awsNetworkPoller) pollCloudTrailLookupEvents(ctx context.Context) (int, error) {
	p.mu.Lock()
	startTime := p.trailStartTimeUTC
	p.mu.Unlock()

	var nextToken *string
	maxTime := startTime
	records := make([]json.RawMessage, 0, 50)
	totalForwarded := 0

	for {
		out, err := p.trailClient.LookupEvents(ctx, &cloudtrail.LookupEventsInput{
			StartTime:  aws.Time(startTime),
			MaxResults: aws.Int32(50),
			NextToken:  nextToken,
		})
		if err != nil {
			return totalForwarded, err
		}
		for _, ev := range out.Events {
			if ev.EventTime != nil && ev.EventTime.After(maxTime) {
				maxTime = *ev.EventTime
			}
			if ev.CloudTrailEvent != nil && json.Valid([]byte(*ev.CloudTrailEvent)) {
				records = append(records, json.RawMessage(*ev.CloudTrailEvent))
			}
			if len(records) >= maxPollerBatchLines {
				if err := p.postJSON(ctx, "/api/v1/aws/cloudtrail/ingest", map[string]any{"records": records}); err != nil {
					return totalForwarded, err
				}
				totalForwarded += len(records)
				records = records[:0]
			}
		}
		if out.NextToken == nil || *out.NextToken == "" || (nextToken != nil && *out.NextToken == *nextToken) {
			break
		}
		nextToken = out.NextToken
	}

	if len(records) > 0 {
		if err := p.postJSON(ctx, "/api/v1/aws/cloudtrail/ingest", map[string]any{"records": records}); err != nil {
			return totalForwarded, err
		}
		totalForwarded += len(records)
	}

	if maxTime.After(startTime) {
		p.mu.Lock()
		p.trailStartTimeUTC = maxTime.Add(time.Second)
		p.mu.Unlock()
	}
	return totalForwarded, nil
}
