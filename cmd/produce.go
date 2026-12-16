package cmd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/conduktor/ctl/pkg/client"
	"github.com/spf13/cobra"
)

// Console's limits for one write.
const (
	maxRecordsPerWrite = 500
	maxBytesPerWrite   = 5 * 1024 * 1024
	// writeEnvelope leaves room for {"records":[...],"dryRun":true} around the records.
	writeEnvelope = 64
	maxInputLine  = 16 * 1024 * 1024
)

type payloadToWrite struct {
	Data json.RawMessage `json:"data"`
}

type headerToWrite struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Encoding string `json:"encoding"`
}

type recordToWrite struct {
	Key       *payloadToWrite `json:"key,omitempty"`
	Value     *payloadToWrite `json:"value"`
	Headers   []headerToWrite `json:"headers,omitempty"`
	Partition *int            `json:"partition,omitempty"`
}

// recordEncoder turns one input line into a record of the write API.
type recordEncoder struct {
	jsonLines    bool
	key          *string
	keyDelimiter string
	headers      []headerToWrite
	partition    *int
	tombstone    bool
}

func (encoder recordEncoder) encode(line []byte) (json.RawMessage, error) {
	if encoder.jsonLines {
		var record map[string]json.RawMessage
		if err := json.Unmarshal(line, &record); err != nil || record == nil {
			return nil, errors.New("not a JSON object, -J expects one record per line as consume -J prints it")
		}
		_, hasKey := record["key"]
		_, hasValue := record["value"]
		for _, part := range []string{"key", "value"} {
			var payload struct {
				Truncated bool `json:"truncated"`
			}
			if json.Unmarshal(record[part], &payload) == nil && payload.Truncated {
				return nil, fmt.Errorf("the %s was over the size limit when it was read, so its data is missing: read it again with consume --max-payload-size", part)
			}
		}
		// consume -J drops null fields, so a keyless tombstone is a record event with neither key nor value.
		if !hasKey && !hasValue && string(record["event"]) != `"record"` {
			return nil, errors.New("no key and no value, -J expects one record per line as consume -J prints it")
		}
		return line, nil
	}
	record := recordToWrite{Headers: encoder.headers, Partition: encoder.partition}
	value := string(line)
	if encoder.key != nil {
		record.Key = textPayload(*encoder.key)
	} else if encoder.keyDelimiter != "" {
		if key, rest, found := strings.Cut(value, encoder.keyDelimiter); found {
			record.Key, value = textPayload(key), rest
		}
	}
	if !encoder.tombstone {
		record.Value = textPayload(value)
	}
	return json.Marshal(record)
}

// textPayload sends a JSON object or array as JSON, so it can match an Avro, Protobuf or JSON schema, and anything else as a string.
func textPayload(text string) *payloadToWrite {
	trimmed := strings.TrimSpace(text)
	if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(trimmed)) {
		return &payloadToWrite{Data: json.RawMessage(trimmed)}
	}
	data, _ := json.Marshal(text)
	return &payloadToWrite{Data: data}
}

func parseHeaders(headers []string) ([]headerToWrite, error) {
	parsed := make([]headerToWrite, 0, len(headers))
	for _, header := range headers {
		name, value, found := strings.Cut(header, "=")
		if !found || name == "" {
			return nil, fmt.Errorf("invalid header %q, expected name=value", header)
		}
		parsed = append(parsed, headerToWrite{Name: name, Value: value, Encoding: "utf8"})
	}
	return parsed, nil
}

type produceOutput struct {
	out       io.Writer
	status    io.Writer
	topic     string
	dryRun    bool
	report    bool
	jsonLines bool
	quiet     bool
}

type batch struct {
	records []json.RawMessage
	size    int
	// lines holds the input line of each record: -J skips blank lines.
	lines []int
}

func (current batch) span() string {
	first, last := current.lines[0], current.lines[len(current.lines)-1]
	if first == last {
		return fmt.Sprintf("line %d", first)
	}
	return fmt.Sprintf("lines %d to %d", first, last)
}

// batchError says what a failed write left of its batch, and wraps the error of the write.
type batchError struct {
	message string
	cause   error
	partial bool
}

func (e *batchError) Error() string { return e.message }
func (e *batchError) Unwrap() error { return e.cause }

// failed explains a failed write. Console checks a whole batch before writing it, so a batch it refuses (4xx) wrote nothing, and a
// refusal for one record names it by its input line. A batch that fails later, while Kafka writes it (5xx, or no answer), may be
// partly written.
func (current batch) failed(number int, err error) error {
	var refused *client.HTTPError
	if !errors.As(err, &refused) || refused.Status >= 500 {
		return &batchError{fmt.Sprintf("batch %d (%s) may be partly written, check the topic before writing it again: %s", number, current.span(), err), err, true}
	}
	if index := refused.Index; index != nil && *index >= 0 && *index < len(current.lines) {
		reason := refused.Reason
		if reason == "" {
			reason = refused.Message
		}
		return &batchError{fmt.Sprintf("line %d can not be written (%d): %s; nothing of batch %d (%s) was written", current.lines[*index], refused.Status, reason, number, current.span()), err, false}
	}
	return &batchError{fmt.Sprintf("batch %d (%s) was not written: %s", number, current.span(), err), err, false}
}

// produce writes the input lines in batches. A failure names the input lines of the batch that failed, and the count of records written
// before it.
func produce(input io.Reader, encode func([]byte) (json.RawMessage, error), write func(client.WriteRecordsRequest) (client.WriteRecordsResponse, error), output produceOutput) error {
	written, batches := 0, 0
	current := batch{}
	send := func() error {
		if len(current.records) == 0 {
			return nil
		}
		batches++
		response, err := write(client.WriteRecordsRequest{Records: current.records, DryRun: output.dryRun})
		if err != nil {
			return current.failed(batches, err)
		}
		for _, result := range response.Results {
			output.printResult(result)
		}
		written += len(current.records)
		current = batch{}
		return nil
	}

	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 0, 64*1024), maxInputLine)
	line := 0
	err := func() error {
		for scanner.Scan() {
			line++
			if output.jsonLines && len(bytes.TrimSpace(scanner.Bytes())) == 0 {
				continue
			}
			record, err := encode(scanner.Bytes())
			if err != nil {
				return fmt.Errorf("line %d: %w", line, err)
			}
			if len(record)+writeEnvelope > maxBytesPerWrite {
				return fmt.Errorf("line %d: the record takes %d bytes, more than the %d MB Console accepts in one write", line, len(record), maxBytesPerWrite/1024/1024)
			}
			if len(current.records) == maxRecordsPerWrite || current.size+len(record)+1+writeEnvelope > maxBytesPerWrite {
				if err := send(); err != nil {
					return err
				}
			}
			current.records = append(current.records, json.RawMessage(bytes.Clone(record)))
			current.size += len(record) + 1
			current.lines = append(current.lines, line)
		}
		if err := scanner.Err(); errors.Is(err, bufio.ErrTooLong) {
			return fmt.Errorf("line %d: the record takes more than the %d MB Console accepts in one write", line+1, maxBytesPerWrite/1024/1024)
		} else if err != nil {
			return err
		}
		return send()
	}()

	var failed *batchError
	partial := errors.As(err, &failed) && failed.partial
	switch {
	case output.dryRun && err != nil:
		output.statusf("%% Dry run: nothing written\n")
	case output.dryRun:
		output.statusf("%% Dry run: %s valid (%s), nothing written\n", plural(written, "record", "records"), plural(batches, "batch", "batches"))
	case partial:
		output.statusf("%% Produced %s to %s before the error, and maybe part of the batch that failed\n", plural(written, "record", "records"), output.topic)
	case err != nil && written > 0:
		output.statusf("%% Produced %s to %s before the error\n", plural(written, "record", "records"), output.topic)
	case err == nil:
		output.statusf("%% Produced %s to %s (%s)\n", plural(written, "record", "records"), output.topic, plural(batches, "batch", "batches"))
	}
	return err
}

func (output produceOutput) printResult(result client.WrittenRecord) {
	if !output.report {
		return
	}
	if output.jsonLines {
		line, _ := json.Marshal(result)
		fmt.Fprintln(output.out, string(line))
		return
	}
	position := "dry run"
	if result.Partition != nil && result.Offset != nil {
		position = fmt.Sprintf("[%d] @ %d", *result.Partition, *result.Offset)
	}
	var formats []string
	for _, part := range []struct {
		name    string
		payload client.WrittenPayload
	}{{"key", result.Key}, {"value", result.Value}} {
		if part.payload.Type == "" {
			continue
		}
		format := part.name + ": " + part.payload.Type
		if schema := part.payload.Schema; schema != nil && schema.Subject != "" {
			format += fmt.Sprintf(", schema %s v%d (id %s)", schema.Subject, schema.Version, schema.ID)
		} else if schema != nil {
			format += ", schema id " + schema.ID
		}
		formats = append(formats, format)
	}
	fmt.Fprintf(output.out, "%s %s (%s)\n", output.topic, position, strings.Join(formats, "; "))
}

func (output produceOutput) statusf(format string, args ...any) {
	if !output.quiet {
		fmt.Fprintf(output.status, format, args...)
	}
}

// topicArg names what is missing, where cobra would say "accepts 1 arg(s), received 0".
func topicArg(cmd *cobra.Command, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("%s takes one topic, got %d arguments", cmd.Name(), len(args))
	}
	return nil
}

func plural(count int, one, many string) string {
	if count == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", count, many)
}

func initProduce() {
	var cluster, key, keyDelimiter, file string
	var headers []string
	var partition int
	var tombstone bool
	output := produceOutput{out: os.Stdout, status: os.Stderr}

	produceCmd := &cobra.Command{
		Use:   "produce <topic> --cluster <name>",
		Short: "Write records to a topic (beta)",
		Long: `Write each line of stdin, or of the file given with -l, as a record.

A line holding a JSON object or array is written as JSON, anything else as a string. Without a type, Console serializes
the record with the latest schema of the topic's subject when there is one, so JSON lines can fill an Avro topic.
Records are sent in batches of 500. Console checks a whole batch before writing it: a refused batch writes nothing,
the batches before it are written, and a record it refuses is named by its input line. A batch that fails while Kafka
writes it (an error 500) may be partly written.
Status lines start with % and go to stderr. The exit code is 1 when a write fails.`,
		Example: `  echo hello | conduktor produce events --cluster dev -k k1 -H source=cli
  conduktor produce users --cluster dev -K , -l users.csv
  conduktor consume orders --cluster prod -J | conduktor produce orders-copy --cluster prod -J
  conduktor produce users --cluster prod -k user-42 --tombstone`,
		Args: topicArg,
		Run: func(cmd *cobra.Command, args []string) {
			output.topic = args[0]
			err := func() error {
				encoder := recordEncoder{jsonLines: output.jsonLines, keyDelimiter: keyDelimiter, tombstone: tombstone}
				if cmd.Flags().Changed("key") {
					encoder.key = &key
				}
				if partition >= 0 {
					encoder.partition = &partition
				} else if partition != -1 {
					return fmt.Errorf("invalid partition %d, expected -1 (any) or a partition number", partition)
				}
				parsed, err := parseHeaders(headers)
				if err != nil {
					return err
				}
				encoder.headers = parsed

				var input io.Reader = os.Stdin
				switch {
				case encoder.tombstone:
					if encoder.key == nil {
						return errors.New("--tombstone needs the key to delete, given with -k")
					}
					input = strings.NewReader("\n")
				case file != "":
					opened, err := os.Open(file)
					if err != nil {
						return err
					}
					defer opened.Close()
					input = opened
				}
				write := func(request client.WriteRecordsRequest) (client.WriteRecordsResponse, error) {
					return consoleAPIClient().WriteRecords(cluster, output.topic, request)
				}
				return produce(input, encoder.encode, write, output)
			}()
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: %s\n", err)
				os.Exit(1)
			}
		},
	}

	produceCmd.Flags().StringVar(&cluster, "cluster", "", "Name of the cluster")
	produceCmd.Flags().StringVarP(&key, "key", "k", "", "Key of every record")
	produceCmd.Flags().StringVarP(&keyDelimiter, "key-delimiter", "K", "", "Split each line at the first delimiter into key and value")
	produceCmd.Flags().StringArrayVarP(&headers, "header", "H", nil, "Header name=value, repeatable")
	produceCmd.Flags().IntVarP(&partition, "partition", "p", -1, "Partition to write to (-1: chosen by the key)")
	produceCmd.Flags().StringVarP(&file, "file", "l", "", "Read the records from this file instead of stdin")
	produceCmd.Flags().BoolVarP(&output.jsonLines, "json", "J", false, "Read one record per line as consume -J prints it, and print -T results as JSON")
	produceCmd.Flags().BoolVar(&output.dryRun, "dry-run", false, "Check every record against Console without writing it")
	produceCmd.Flags().BoolVarP(&output.report, "report", "T", false, "Print where each record was written")
	produceCmd.Flags().BoolVar(&tombstone, "tombstone", false, "Write one record with the -k key and a null value, to delete the key from a compacted topic")
	produceCmd.Flags().BoolVarP(&output.quiet, "quiet", "q", false, "Do not print the % status lines")
	_ = produceCmd.MarkFlagRequired("cluster")
	produceCmd.MarkFlagsMutuallyExclusive("json", "key")
	produceCmd.MarkFlagsMutuallyExclusive("json", "key-delimiter")
	produceCmd.MarkFlagsMutuallyExclusive("json", "header")
	produceCmd.MarkFlagsMutuallyExclusive("json", "partition")
	produceCmd.MarkFlagsMutuallyExclusive("json", "tombstone")
	produceCmd.MarkFlagsMutuallyExclusive("file", "tombstone")
	rootCmd.AddCommand(produceCmd)
}
