package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/conduktor/ctl/pkg/client"
	"github.com/spf13/cobra"
)

type recordPayload struct {
	Data        json.RawMessage `json:"data"`
	DecodeError *string         `json:"decodeError"`
	// Truncated is a payload over Console's record size limit, sent with empty data.
	Truncated bool `json:"truncated"`
	Size      *int `json:"size"`
}

type readEvent struct {
	Event     string         `json:"event"`
	Partition int            `json:"partition"`
	Offset    int64          `json:"offset"`
	Key       *recordPayload `json:"key"`
	Value     *recordPayload `json:"value"`
	Reason    endReason      `json:"reason"`
	Count     int64          `json:"count"`
	Positions map[int]int64  `json:"positions"`
	Title     string         `json:"title"`
	Msg       string         `json:"msg"`
}

// consumeOutput prints records to out, and % status lines to status unless quiet.
type consumeOutput struct {
	out          io.Writer
	status       io.Writer
	jsonLines    bool
	keyDelimiter string
	quiet        bool
}

// reader runs one read and hands each line of its stream to onEvent.
type reader func(request client.ReadRecordsRequest, onEvent func([]byte) error) error

// consume runs a read and prints it. A read Console stops at its limit goes on from the positions it ended at, so the limit only shows in
// the status lines. Without --until, the requests that go on stop at started: each request reads to the end of the topic as it is when
// that request starts, so on a topic written faster than it is read they would never end. Console stops each partition at its first
// record stamped after started, so started keeps its milliseconds: cut to the second, it would drop the records written in the second
// the read started, such as those of a produce run just before.
func consume(read reader, request client.ReadRecordsRequest, started time.Time, output consumeOutput) error {
	untilEnd := request.Until == ""
	var total int64
	truncated := 0
	// Shown even with -q, or a record printed empty passes for an empty one.
	defer func() {
		if truncated > 0 {
			fmt.Fprintf(output.status, "%% %s over the size limit, printed without the data: read them with --max-payload-size, up to 16MB\n",
				plural(truncated, "record was", "records were"))
		}
	}()
	for requests := 1; ; requests++ {
		end, err := readOnce(read, request, output, &truncated)
		if err != nil {
			return err
		}
		if untilEnd && end.Reason == until {
			end.Reason = endOfTopic
		}
		total += end.Count
		next, more := nextRequest(request, end)
		if more && untilEnd {
			next.Until = formatInstant(started)
		}
		if !more {
			output.statusf("%% %s: %s%s, next offsets %s\n", end.Reason, plural(int(total), "record", "records"), inRequests(requests), formatPositions(end.Positions))
			if end.Reason == maxRecords {
				// Shown even with -q, or a read cut by Console passes for a whole one.
				fmt.Fprintf(output.status, "%% Stopped at Console's limit of %d records per read, the topic may have more\n", maxRecordsPerRead)
			}
			return nil
		}
		output.statusf("%% Read %s, continuing from %s\n", plural(int(total), "record", "records"), formatPositions(end.Positions))
		request = next
	}
}

// nextRequest goes on with a read Console stopped at its limit, from the positions it ended at and with what is left of -c. A --last read
// can not go on: its records are the newest ones, not the ones after its positions.
func nextRequest(request client.ReadRecordsRequest, end readEvent) (client.ReadRecordsRequest, bool) {
	if end.Reason != maxRecords || request.Last != 0 || request.Limit != 0 && int64(request.Limit) <= end.Count {
		return request, false
	}
	next := client.ReadRecordsRequest{Offsets: end.Positions, Until: request.Until, MaxPayloadSize: request.MaxPayloadSize}
	if request.Limit != 0 {
		next.Limit = request.Limit - int(end.Count)
	}
	return next, true
}

func inRequests(requests int) string {
	if requests == 1 {
		return ""
	}
	return fmt.Sprintf(" in %d requests", requests)
}

// readOnce prints the records of one read and returns its end event, and counts in truncated the records Console cut. A read only succeeds
// once its end event arrived: a stream cut before it is an error.
func readOnce(read reader, request client.ReadRecordsRequest, output consumeOutput, truncated *int) (readEvent, error) {
	var end *readEvent
	err := read(request, func(line []byte) error {
		var event readEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return fmt.Errorf("unexpected line from Console: %s", line)
		}
		switch event.Event {
		case "record":
			if output.warnTruncated(event) {
				*truncated++
			}
			output.printRecord(event, line)
		case "end":
			end = &event
		case "error":
			if event.Msg == "" || event.Msg == event.Title {
				return errors.New(event.Title)
			}
			return fmt.Errorf("%s: %s", event.Title, event.Msg)
		}
		return nil
	})
	if err != nil {
		return readEvent{}, err
	}
	if end == nil {
		return readEvent{}, errors.New("the read stopped before its end, the connection was closed")
	}
	return *end, nil
}

// warnTruncated says which payloads of a record Console cut at its record size limit, and whether there was any.
func (output consumeOutput) warnTruncated(event readEvent) bool {
	cut := false
	for _, part := range []struct {
		name    string
		payload *recordPayload
	}{{"key", event.Key}, {"value", event.Value}} {
		if part.payload == nil || !part.payload.Truncated {
			continue
		}
		cut = true
		size := ""
		if part.payload.Size != nil {
			size = fmt.Sprintf(" (%d bytes)", *part.payload.Size)
		}
		output.statusf("%% Partition %d offset %d: the %s%s is over the size limit, it was not returned\n", event.Partition, event.Offset, part.name, size)
	}
	return cut
}

func (output consumeOutput) printRecord(event readEvent, line []byte) {
	if output.jsonLines {
		fmt.Fprintln(output.out, string(line))
		return
	}
	value := output.render(event, "value", event.Value)
	if output.keyDelimiter != "" {
		value = output.render(event, "key", event.Key) + output.keyDelimiter + value
	}
	fmt.Fprintln(output.out, value)
}

// render prints strings unquoted and anything else as compact JSON. A null or undecodable payload is an empty string, so each record
// stays on one line of the output; the reason a payload could not be decoded goes to the status lines.
func (output consumeOutput) render(event readEvent, part string, payload *recordPayload) string {
	if payload == nil {
		return ""
	}
	if payload.DecodeError != nil {
		output.statusf("%% Partition %d offset %d: the %s could not be decoded: %s\n", event.Partition, event.Offset, part, *payload.DecodeError)
		return ""
	}
	var text string
	if err := json.Unmarshal(payload.Data, &text); err == nil {
		return text
	}
	return string(payload.Data)
}

func (output consumeOutput) statusf(format string, args ...any) {
	if !output.quiet {
		fmt.Fprintf(output.status, format, args...)
	}
}

type endReason string

const (
	endOfTopic   endReason = "endOfTopic"
	limitReached endReason = "limitReached"
	maxRecords   endReason = "maxRecords"
	until        endReason = "until"
)

func (reason endReason) String() string {
	switch reason {
	case endOfTopic:
		return "Reached end of topic"
	case limitReached:
		return "Reached -c"
	case maxRecords:
		return "Reached Console's limit"
	case until:
		return "Reached --until"
	default:
		return string(reason)
	}
}

func formatPositions(positions map[int]int64) string {
	if len(positions) == 0 {
		return "none"
	}
	partitions := make([]int, 0, len(positions))
	for partition := range positions {
		partitions = append(partitions, partition)
	}
	sort.Ints(partitions)
	parts := make([]string, 0, len(partitions))
	for _, partition := range partitions {
		parts = append(parts, fmt.Sprintf("%d:%d", partition, positions[partition]))
	}
	return strings.Join(parts, ",")
}

// maxRecordsPerRead is the most records Console returns in one read.
const maxRecordsPerRead = 10000

// readFlags are the flags that choose the records of a read.
type readFlags struct {
	partitions  []int
	offsets     []string
	from, until string
	count, last int
	// countSet and lastSet tell -c 0 and --last 0 from flags not given.
	countSet, lastSet bool
	perPartition      bool
	all               bool
	maxPayloadSize    string
}

// maxPayloadSize is the largest --max-payload-size Console accepts.
const maxPayloadSize = 16 * 1024 * 1024

// payloadSize reads a size in bytes, or with a KB or MB suffix counted in 1024s, such as 512KB or 2MB.
func payloadSize(value string) (int, error) {
	text := strings.ToUpper(strings.TrimSpace(value))
	unit := 1
	for _, suffix := range []struct {
		names []string
		bytes int
	}{{[]string{"MIB", "MB", "M"}, 1024 * 1024}, {[]string{"KIB", "KB", "K"}, 1024}, {[]string{"B"}, 1}} {
		for _, name := range suffix.names {
			if trimmed, found := strings.CutSuffix(text, name); found {
				text, unit = strings.TrimSpace(trimmed), suffix.bytes
				break
			}
		}
		if unit != 1 {
			break
		}
	}
	count, err := strconv.Atoi(text)
	switch {
	case err != nil || count <= 0:
		return 0, fmt.Errorf("--max-payload-size %s is not a size, such as 512KB or 2MB", value)
	case count > maxPayloadSize/unit:
		return 0, fmt.Errorf("--max-payload-size %s is more than the 16MB Console returns per key or value", value)
	}
	return count * unit, nil
}

const unboundedRead = "choose what to read: --last N, -c N, --from, --offset or --until, or --all to read the whole topic"

// readRequest turns the flags into a read, durations such as 1h being counted back from now.
func readRequest(flags readFlags, now time.Time) (client.ReadRecordsRequest, error) {
	request := client.ReadRecordsRequest{Partitions: flags.partitions}
	if flags.maxPayloadSize != "" {
		size, err := payloadSize(flags.maxPayloadSize)
		if err != nil {
			return request, err
		}
		request.MaxPayloadSize = size
	}
	if flags.lastSet && flags.last <= 0 {
		return request, fmt.Errorf("--last %d is not a positive number of records", flags.last)
	}
	if flags.countSet && flags.count <= 0 {
		return request, fmt.Errorf("-c %d is not a positive number of records", flags.count)
	}
	if flags.last != 0 {
		if flags.from != "" || len(flags.offsets) > 0 || flags.until != "" || flags.count != 0 {
			return request, errors.New("--last can not be combined with --from, --offset, --until or -c")
		}
		request.Last = flags.last
		request.PerPartition = flags.perPartition
		return request, nil
	}
	if flags.perPartition {
		return request, errors.New("--per-partition needs --last")
	}
	if !flags.all && flags.count == 0 && flags.from == "" && len(flags.offsets) == 0 && flags.until == "" {
		return request, errors.New(unboundedRead)
	}
	if len(flags.offsets) > 0 {
		if flags.from != "" || len(flags.partitions) > 0 {
			return request, errors.New("--offset can not be combined with --from or -p: it names the partitions to read and where to start")
		}
		offsets, err := partitionOffsets(flags.offsets)
		if err != nil {
			return request, err
		}
		request.Offsets = offsets
	} else {
		from, err := startPosition(flags.from, now)
		if err != nil {
			return request, err
		}
		request.From = from
	}
	request.Until = instantOrDuration(flags.until, now)
	request.Limit = flags.count
	return request, nil
}

// partitionOffsets reads partition:offset pairs, such as the next offsets a read ended with.
func partitionOffsets(pairs []string) (map[int]int64, error) {
	offsets := make(map[int]int64, len(pairs))
	for _, pair := range pairs {
		partition, offset, found := strings.Cut(pair, ":")
		p, partitionErr := strconv.Atoi(partition)
		o, offsetErr := strconv.ParseInt(offset, 10, 64)
		if !found || partitionErr != nil || offsetErr != nil || p < 0 || o < 0 {
			return nil, fmt.Errorf("--offset %s is not partition:offset, such as 0:1200", pair)
		}
		if _, repeated := offsets[p]; repeated {
			return nil, fmt.Errorf("--offset names partition %d twice", p)
		}
		offsets[p] = o
	}
	return offsets, nil
}

// startPosition accepts kcat's beginning next to the API's earliest. A read stops at the end of the topic as it was when it started,
// so starting at the end would always read nothing until reads can follow the topic.
func startPosition(from string, now time.Time) (string, error) {
	switch from {
	case "beginning":
		return "earliest", nil
	case "end", "latest":
		return "", fmt.Errorf("--from %s would read nothing: a read stops at the end of the topic as it was when it started, use --last to read its newest records", from)
	default:
		return instantOrDuration(from, now), nil
	}
}

// instantOrDuration reads a duration such as 1h, 30m or 2d as that long ago: a read never looks into the future, so a leading - is
// optional.
func instantOrDuration(value string, now time.Time) string {
	if ago, ok := durationAgo(strings.TrimPrefix(value, "-")); ok {
		return formatInstant(now.Add(-ago))
	}
	return value
}

// formatInstant keeps the milliseconds of Kafka timestamps, which Console compares instants with.
func formatInstant(instant time.Time) string {
	return instant.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

func durationAgo(value string) (time.Duration, bool) {
	if days, found := strings.CutSuffix(value, "d"); found {
		count, err := strconv.Atoi(days)
		return time.Duration(count) * 24 * time.Hour, err == nil && count >= 0
	}
	duration, err := time.ParseDuration(value)
	return duration, err == nil && duration >= 0
}

func initConsume() {
	var cluster string
	var flags readFlags
	output := consumeOutput{out: os.Stdout, status: os.Stderr}

	consumeCmd := &cobra.Command{
		Use:   "consume <topic> --cluster <name> (--all | --last N | -c N | --from <start> | --offset <partition:offset> | --until <end>)",
		Short: "Read the records of a topic (beta)",
		Long: `Read the records of a topic and print each value on its own line.

Say what to read: --last, -c, --from, --offset or --until, or --all for the whole topic.
The read stops at the end of the topic, at --until or after -c records. Console returns at most 10,000 records per request: consume goes on
from where each request stopped, so a whole topic can be read. Without --until, records written after the read started are not read.
--last N reads the N newest records of the topic, whatever their partition; with --per-partition, the N newest of each partition. It reads
at most 10,000 records.
--offset starts each partition it names at its own offset, and reads only those partitions: pass the next offsets a read ended with to resume it.
--from and --until take an ISO-8601 instant or a duration back from now, such as 1h, 15m or 2d.
With -J each line is the record as Console returns it, as JSON.
Console does not return a key or value over its record size limit (CDK_KAFKAADMIN_RECORDSIZELIMIT, 100 KiB by default):
it is printed empty, with a % line, and a last % line counts these records even with -q. --max-payload-size raises the
limit for the read, up to 16MB; a Console without this option ignores it.
Status lines start with % and go to stderr. The exit code is 1 when the read fails.`,
		Example: `  conduktor consume orders --cluster prod --all
  conduktor consume orders --cluster prod --last 5
  conduktor consume orders --cluster prod --last 1 --per-partition -K ' => '
  conduktor consume orders --cluster prod --from 1h -c 100
  conduktor consume orders --cluster prod --offset 0:1200,2:37
  conduktor consume orders --cluster prod --from 2026-01-01T00:00:00Z -J | jq .value.data`,
		Args: topicArg,
		Run: func(cmd *cobra.Command, args []string) {
			now := time.Now()
			flags.countSet, flags.lastSet = cmd.Flags().Changed("count"), cmd.Flags().Changed("last")
			request, err := readRequest(flags, now)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: %s\n", err)
				os.Exit(1)
			}
			read := func(request client.ReadRecordsRequest, onEvent func([]byte) error) error {
				return consoleAPIClient().ReadRecords(cluster, args[0], request, onEvent)
			}
			if err := consume(read, request, now, output); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %s\n", err)
				os.Exit(1)
			}
		},
	}

	consumeCmd.Flags().StringVar(&cluster, "cluster", "", "Name of the cluster")
	consumeCmd.Flags().IntSliceVarP(&flags.partitions, "partition", "p", nil, "Partition to read, repeatable (all partitions by default)")
	consumeCmd.Flags().StringVar(&flags.from, "from", "", "Where to start: beginning, an ISO-8601 instant or a duration ago such as 1h or 2d")
	consumeCmd.Flags().StringSliceVar(&flags.offsets, "offset", nil, "Where to start in a partition, as partition:offset, repeatable or comma-separated")
	consumeCmd.Flags().StringVar(&flags.until, "until", "", "Where to stop: end, an ISO-8601 instant or a duration ago such as 10m")
	consumeCmd.Flags().IntVarP(&flags.count, "count", "c", 0, "Stop after this many records")
	consumeCmd.Flags().IntVar(&flags.last, "last", 0, "Read the N newest records of the topic")
	consumeCmd.Flags().BoolVar(&flags.all, "all", false, "Read the whole topic, from the beginning to the end")
	consumeCmd.Flags().BoolVar(&flags.perPartition, "per-partition", false, "With --last, read the N newest records of each partition")
	consumeCmd.Flags().BoolVarP(&output.jsonLines, "json", "J", false, "Print each record as JSON, one per line")
	consumeCmd.Flags().StringVarP(&output.keyDelimiter, "key-delimiter", "K", "", "Print the key, this delimiter, then the value")
	consumeCmd.Flags().StringVar(&flags.maxPayloadSize, "max-payload-size", "", "Largest key or value to read whole, such as 512KB or 2MB, up to 16MB (Console's record size limit by default)")
	consumeCmd.Flags().BoolVarP(&output.quiet, "quiet", "q", false, "Do not print the % status lines")
	_ = consumeCmd.MarkFlagRequired("cluster")
	rootCmd.AddCommand(consumeCmd)
}
