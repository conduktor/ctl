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
}

type readEvent struct {
	Event     string           `json:"event"`
	Partition int              `json:"partition"`
	Offset    int64            `json:"offset"`
	Key       *recordPayload   `json:"key"`
	Value     *recordPayload   `json:"value"`
	Reason    endReason        `json:"reason"`
	Count     int64            `json:"count"`
	Positions map[string]int64 `json:"positions"`
	Title     string           `json:"title"`
	Msg       string           `json:"msg"`
}

// consumeOutput prints records to out, and % status lines to status unless quiet.
type consumeOutput struct {
	out          io.Writer
	status       io.Writer
	jsonLines    bool
	keyDelimiter string
	quiet        bool
}

// consume runs a read and prints it. A read only succeeds once its end event arrived: a stream cut before it is an error.
func consume(read func(onEvent func([]byte) error) error, output consumeOutput) error {
	ended := false
	err := read(func(line []byte) error {
		var event readEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return fmt.Errorf("unexpected line from Console: %s", line)
		}
		switch event.Event {
		case "record":
			output.printRecord(event, line)
		case "end":
			ended = true
			output.statusf("%% %s: %d records, next offsets %s\n", event.Reason, event.Count, formatPositions(event.Positions))
			if event.Reason == maxRecords {
				// Shown even with -q, or a read cut by Console passes for a whole one.
				fmt.Fprintf(output.status, "%% Stopped at Console's limit of %d records per read, the topic may have more\n", maxRecordsPerRead)
			}
		case "error":
			if event.Msg == "" || event.Msg == event.Title {
				return errors.New(event.Title)
			}
			return fmt.Errorf("%s: %s", event.Title, event.Msg)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !ended {
		return errors.New("the read stopped before its end, the connection was closed")
	}
	return nil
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

func formatPositions(positions map[string]int64) string {
	if len(positions) == 0 {
		return "none"
	}
	partitions := make([]string, 0, len(positions))
	for partition := range positions {
		partitions = append(partitions, partition)
	}
	sort.Slice(partitions, func(i, j int) bool {
		a, _ := strconv.Atoi(partitions[i])
		b, _ := strconv.Atoi(partitions[j])
		return a < b
	})
	parts := make([]string, 0, len(partitions))
	for _, partition := range partitions {
		parts = append(parts, fmt.Sprintf("%s:%d", partition, positions[partition]))
	}
	return strings.Join(parts, ",")
}

// maxRecordsPerRead is the most records Console returns in one read.
const maxRecordsPerRead = 10000

// readFlags are the flags that choose the records of a read.
type readFlags struct {
	partitions   []int
	offsets      []string
	from, until  string
	count, last  int
	perPartition bool
}

// readRequest turns the flags into a read, durations such as 1h being counted back from now.
func readRequest(flags readFlags, now time.Time) (client.ReadRecordsRequest, error) {
	request := client.ReadRecordsRequest{Partitions: flags.partitions}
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
		return now.Add(-ago).UTC().Format(time.RFC3339)
	}
	return value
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
		Use:   "consume <topic>",
		Short: "Read the records of a topic (preview)",
		Long: `Read the records of a topic and print each value on its own line.

The read stops at the end of the topic as it was when it started, at --until, after -c records, or after 10,000 records.
--last N reads the N newest records of the topic, whatever their partition; with --per-partition, the N newest of each partition.
--offset starts each partition it names at its own offset, and reads only those partitions: pass the next offsets a read ended with to resume it.
--from and --until take an ISO-8601 instant or a duration back from now, such as 1h, 15m or 2d.
With -J each line is the record as Console returns it, as JSON.
Status lines start with % and go to stderr. The exit code is 1 when the read fails.`,
		Example: `  conduktor consume orders --cluster prod
  conduktor consume orders --cluster prod --last 5
  conduktor consume orders --cluster prod --last 1 --per-partition -K ' => '
  conduktor consume orders --cluster prod --from 1h -c 100
  conduktor consume orders --cluster prod --offset 0:1200,2:37
  conduktor consume orders --cluster prod --from 2026-01-01T00:00:00Z -J | jq .value.data`,
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			request, err := readRequest(flags, time.Now())
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: %s\n", err)
				os.Exit(1)
			}
			read := func(onEvent func([]byte) error) error {
				return consoleAPIClient().ReadRecords(cluster, args[0], request, onEvent)
			}
			if err := consume(read, output); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %s\n", err)
				os.Exit(1)
			}
		},
	}

	consumeCmd.Flags().StringVar(&cluster, "cluster", "", "Name of the cluster")
	consumeCmd.Flags().IntSliceVarP(&flags.partitions, "partition", "p", nil, "Partition to read, repeatable (all partitions by default)")
	consumeCmd.Flags().StringVar(&flags.from, "from", "", "Where to start: beginning (default), an ISO-8601 instant or a duration ago such as 1h or 2d")
	consumeCmd.Flags().StringSliceVar(&flags.offsets, "offset", nil, "Where to start in a partition, as partition:offset, repeatable or comma-separated")
	consumeCmd.Flags().StringVar(&flags.until, "until", "", "Where to stop: end (default), an ISO-8601 instant or a duration ago such as 10m")
	consumeCmd.Flags().IntVarP(&flags.count, "count", "c", 0, "Stop after this many records")
	consumeCmd.Flags().IntVar(&flags.last, "last", 0, "Read the N newest records of the topic")
	consumeCmd.Flags().BoolVar(&flags.perPartition, "per-partition", false, "With --last, read the N newest records of each partition")
	consumeCmd.Flags().BoolVarP(&output.jsonLines, "json", "J", false, "Print each record as JSON, one per line")
	consumeCmd.Flags().StringVarP(&output.keyDelimiter, "key-delimiter", "K", "", "Print the key, this delimiter, then the value")
	consumeCmd.Flags().BoolVarP(&output.quiet, "quiet", "q", false, "Do not print the % status lines")
	_ = consumeCmd.MarkFlagRequired("cluster")
	rootCmd.AddCommand(consumeCmd)
}
