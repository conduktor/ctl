package cmd

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/conduktor/ctl/pkg/client"
)

const (
	stringRecord = `{"event":"record","topic":"orders","partition":0,"offset":41,"key":{"type":"string","data":"order-1"},"value":{"type":"string","data":"paid"},"headers":[]}`
	jsonRecord   = `{"event":"record","topic":"orders","partition":1,"offset":7,"value":{"type":"json","data":{"id":1,"tags":["a"]}},"headers":[]}`
	endEvent     = `{"event":"end","reason":"endOfTopic","count":2,"positions":{"10":3,"2":8,"0":42}}`
)

func events(lines ...string) reader {
	return func(_ client.ReadRecordsRequest, onEvent func([]byte) error) error {
		for _, line := range lines {
			if err := onEvent([]byte(line)); err != nil {
				return err
			}
		}
		return nil
	}
}

func runConsume(t *testing.T, output consumeOutput, lines ...string) (string, string, error) {
	t.Helper()
	var out, status bytes.Buffer
	output.out, output.status = &out, &status
	err := consume(events(lines...), client.ReadRecordsRequest{}, time.Now(), output)
	return out.String(), status.String(), err
}

func TestConsumePrintsOneValuePerLine(t *testing.T) {
	out, status, err := runConsume(t, consumeOutput{}, stringRecord, jsonRecord, endEvent)
	if err != nil {
		t.Fatal(err)
	}
	if out != "paid\n{\"id\":1,\"tags\":[\"a\"]}\n" {
		t.Fatalf("unexpected output %q", out)
	}
	if status != "% Reached end of topic: 2 records, next offsets 0:42,2:8,10:3\n" {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestConsumePrintsTheKeyBeforeTheDelimiter(t *testing.T) {
	out, _, err := runConsume(t, consumeOutput{keyDelimiter: " => "}, stringRecord, jsonRecord, endEvent)
	if err != nil {
		t.Fatal(err)
	}
	if out != "order-1 => paid\n => {\"id\":1,\"tags\":[\"a\"]}\n" {
		t.Fatalf("unexpected output %q", out)
	}
}

func TestConsumePrintsRecordEventsAsReceivedWithJ(t *testing.T) {
	out, _, err := runConsume(t, consumeOutput{jsonLines: true}, stringRecord, endEvent)
	if err != nil {
		t.Fatal(err)
	}
	if out != stringRecord+"\n" {
		t.Fatalf("unexpected output %q", out)
	}
}

func TestConsumeKeepsAnUndecodableValueOnItsLine(t *testing.T) {
	undecodable := `{"event":"record","partition":3,"offset":9,"value":{"type":"binary","data":null,"decodeError":"Unknown magic byte"}}`
	out, status, err := runConsume(t, consumeOutput{}, undecodable, stringRecord, endEvent)
	if err != nil {
		t.Fatal(err)
	}
	if out != "\npaid\n" {
		t.Fatalf("unexpected output %q", out)
	}
	if !strings.HasPrefix(status, "% Partition 3 offset 9: the value could not be decoded: Unknown magic byte\n") {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestConsumeQuietDropsTheStatusLines(t *testing.T) {
	_, status, err := runConsume(t, consumeOutput{quiet: true}, stringRecord, endEvent)
	if err != nil || status != "" {
		t.Fatalf("expected no status line, got %q and %v", status, err)
	}
}

func TestConsumeFailsOnAnErrorEvent(t *testing.T) {
	out, _, err := runConsume(t, consumeOutput{}, stringRecord, `{"event":"error","title":"Read failed","msg":"Broker not available"}`)
	if err == nil || err.Error() != "Read failed: Broker not available" {
		t.Fatalf("unexpected error %v", err)
	}
	if out != "paid\n" {
		t.Fatalf("records read before the error must be printed, got %q", out)
	}
}

func TestConsumeFailsWhenTheStreamEndsWithoutItsEndEvent(t *testing.T) {
	_, _, err := runConsume(t, consumeOutput{}, stringRecord)
	if err == nil || !strings.Contains(err.Error(), "before its end") {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestConsumeReturnsTheReadError(t *testing.T) {
	refused := errors.New("403 Forbidden: Cannot read topic orders")
	err := consume(func(client.ReadRecordsRequest, func([]byte) error) error { return refused }, client.ReadRecordsRequest{}, time.Now(), consumeOutput{})
	if !errors.Is(err, refused) {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestStartPositionAcceptsKcatNames(t *testing.T) {
	for from, expected := range map[string]string{"beginning": "earliest", "earliest": "earliest", "": "", "2026-01-01T00:00:00Z": "2026-01-01T00:00:00Z"} {
		if got, err := startPosition(from, time.Now()); err != nil || got != expected {
			t.Errorf("startPosition(%q) = %q, %v, expected %q", from, got, err, expected)
		}
	}
}

func TestStartPositionRefusesTheEndOfTheTopic(t *testing.T) {
	for _, from := range []string{"end", "latest"} {
		if _, err := startPosition(from, time.Now()); err == nil {
			t.Errorf("startPosition(%q) should be refused", from)
		}
	}
}

// requests answers each read with the next stream of lines, and keeps the requests it was given.
type requests struct {
	streams [][]string
	sent    []client.ReadRecordsRequest
}

func (r *requests) read(request client.ReadRecordsRequest, onEvent func([]byte) error) error {
	r.sent = append(r.sent, request)
	return events(r.streams[len(r.sent)-1]...)(request, onEvent)
}

func TestConsumeGoesOnFromWhereConsoleStoppedItsRead(t *testing.T) {
	stream := &requests{streams: [][]string{
		{stringRecord, `{"event":"end","reason":"maxRecords","count":10000,"positions":{"0":10000,"1":3}}`},
		{jsonRecord, `{"event":"end","reason":"maxRecords","count":10000,"positions":{"0":20000,"1":3}}`},
		{stringRecord, `{"event":"end","reason":"endOfTopic","count":4,"positions":{"0":20004,"1":3}}`},
	}}
	var out, status bytes.Buffer
	err := consume(stream.read, client.ReadRecordsRequest{From: "earliest", Until: "2026-12-08T10:00:00Z"}, time.Now(), consumeOutput{out: &out, status: &status})
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "paid\n{\"id\":1,\"tags\":[\"a\"]}\npaid\n" {
		t.Fatalf("unexpected output %q", out.String())
	}
	if status.String() != "% Read 10000 records, continuing from 0:10000,1:3\n"+
		"% Read 20000 records, continuing from 0:20000,1:3\n"+
		"% Reached end of topic: 20004 records in 3 requests, next offsets 0:20004,1:3\n" {
		t.Fatalf("unexpected status %q", status.String())
	}
	expected := []client.ReadRecordsRequest{
		{From: "earliest", Until: "2026-12-08T10:00:00Z"},
		{Offsets: map[int]int64{0: 10000, 1: 3}, Until: "2026-12-08T10:00:00Z"},
		{Offsets: map[int]int64{0: 20000, 1: 3}, Until: "2026-12-08T10:00:00Z"},
	}
	if !reflect.DeepEqual(stream.sent, expected) {
		t.Fatalf("unexpected requests %+v", stream.sent)
	}
}

// The milliseconds matter: cut to the second, the start would drop the records written in the second the read started (R7 of the QA guide).
func TestConsumeStopsTheRequestsThatGoOnAtTheStartOfTheReadWithoutUntil(t *testing.T) {
	stream := &requests{streams: [][]string{
		{`{"event":"end","reason":"maxRecords","count":10000,"positions":{"0":10000}}`},
		{`{"event":"end","reason":"until","count":3,"positions":{"0":10003}}`},
	}}
	started := time.Date(2026, 12, 8, 11, 0, 0, 800_400_000, time.FixedZone("CET", 3600))
	var status bytes.Buffer
	err := consume(stream.read, client.ReadRecordsRequest{From: "earliest"}, started, consumeOutput{out: io.Discard, status: &status})
	if err != nil {
		t.Fatal(err)
	}
	if stream.sent[0].Until != "" || stream.sent[1].Until != "2026-12-08T10:00:00.800Z" {
		t.Fatalf("unexpected requests %+v", stream.sent)
	}
	if !strings.HasSuffix(status.String(), "% Reached end of topic: 10003 records in 2 requests, next offsets 0:10003\n") {
		t.Fatalf("unexpected status %q", status.String())
	}
}

func TestConsumeGoesOnWithWhatIsLeftOfC(t *testing.T) {
	stream := &requests{streams: [][]string{
		{`{"event":"end","reason":"maxRecords","count":10000,"positions":{"0":10000}}`},
		{`{"event":"end","reason":"limitReached","count":2000,"positions":{"0":12000}}`},
	}}
	err := consume(stream.read, client.ReadRecordsRequest{Limit: 12000}, time.Now(), consumeOutput{out: io.Discard, status: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if len(stream.sent) != 2 || stream.sent[1].Limit != 2000 {
		t.Fatalf("unexpected requests %+v", stream.sent)
	}
}

func TestConsumeStopsWhenConsolesLimitIsAlsoC(t *testing.T) {
	stream := &requests{streams: [][]string{{`{"event":"end","reason":"maxRecords","count":10000,"positions":{"0":10000}}`}}}
	err := consume(stream.read, client.ReadRecordsRequest{Limit: 10000}, time.Now(), consumeOutput{out: io.Discard, status: io.Discard})
	if err != nil || len(stream.sent) != 1 {
		t.Fatalf("expected a single request, got %+v and %v", stream.sent, err)
	}
}

func TestConsumeWarnsWhenConsolesLimitCutsLastEvenWhenQuiet(t *testing.T) {
	stream := &requests{streams: [][]string{{stringRecord, `{"event":"end","reason":"maxRecords","count":10000,"positions":{"0":10000}}`}}}
	var status bytes.Buffer
	err := consume(stream.read, client.ReadRecordsRequest{Last: 20000}, time.Now(), consumeOutput{out: io.Discard, status: &status, quiet: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(stream.sent) != 1 || status.String() != "% Stopped at Console's limit of 10000 records per read, the topic may have more\n" {
		t.Fatalf("unexpected requests %+v or status %q", stream.sent, status.String())
	}
}

func TestConsumeFailsWhenAContinuedReadFails(t *testing.T) {
	stream := &requests{streams: [][]string{
		{`{"event":"end","reason":"maxRecords","count":10000,"positions":{"0":10000}}`},
		{stringRecord},
	}}
	err := consume(stream.read, client.ReadRecordsRequest{}, time.Now(), consumeOutput{out: io.Discard, status: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "before its end") {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestConsumeSaysWhenItReachedC(t *testing.T) {
	limited := `{"event":"end","reason":"limitReached","count":1,"positions":{"0":42}}`
	_, status, err := runConsume(t, consumeOutput{}, stringRecord, limited)
	if err != nil {
		t.Fatal(err)
	}
	if status != "% Reached -c: 1 record, next offsets 0:42\n" {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestReadRequestCountsDurationsBackFromNow(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 30, 0, 0, time.FixedZone("CET", 3600))
	request, err := readRequest(readFlags{from: "1h", until: "-15m", count: 10, partitions: []int{2}}, now)
	if err != nil {
		t.Fatal(err)
	}
	expected := client.ReadRecordsRequest{Partitions: []int{2}, From: "2026-12-07T08:30:00.000Z", Until: "2026-12-07T09:15:00.000Z", Limit: 10}
	if !reflect.DeepEqual(request, expected) {
		t.Fatalf("unexpected request %+v", request)
	}
}

func TestReadRequestKeepsInstantsAndKcatNames(t *testing.T) {
	request, err := readRequest(readFlags{from: "beginning", until: "2026-01-01T00:00:00Z"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if request.From != "earliest" || request.Until != "2026-01-01T00:00:00Z" {
		t.Fatalf("unexpected request %+v", request)
	}
}

func TestReadRequestAsksForTheNewestRecords(t *testing.T) {
	request, err := readRequest(readFlags{last: 5, perPartition: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request, client.ReadRecordsRequest{Last: 5, PerPartition: true}) {
		t.Fatalf("unexpected request %+v", request)
	}
}

func TestReadRequestRefusesLastWithAnotherBound(t *testing.T) {
	for _, flags := range []readFlags{{last: 5, from: "-1h"}, {last: 5, offsets: []string{"0:3"}}, {last: 5, until: "end"}, {last: 5, count: 3}} {
		if _, err := readRequest(flags, time.Now()); err == nil || err.Error() != "--last can not be combined with --from, --offset, --until or -c" {
			t.Errorf("readRequest(%+v) = %v", flags, err)
		}
	}
}

func TestReadRequestNeedsABoundOrAll(t *testing.T) {
	for _, flags := range []readFlags{{}, {partitions: []int{0}}} {
		if _, err := readRequest(flags, time.Now()); err == nil || err.Error() != unboundedRead {
			t.Errorf("readRequest(%+v) = %v", flags, err)
		}
	}
	request, err := readRequest(readFlags{all: true, partitions: []int{0}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request, client.ReadRecordsRequest{Partitions: []int{0}}) {
		t.Fatalf("unexpected request %+v", request)
	}
}

func TestReadRequestRefusesPerPartitionWithoutLast(t *testing.T) {
	if _, err := readRequest(readFlags{perPartition: true}, time.Now()); err == nil || err.Error() != "--per-partition needs --last" {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestReadRequestReadsDaysAgo(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 30, 0, 0, time.UTC)
	request, err := readRequest(readFlags{from: "2d"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if request.From != "2026-12-05T10:30:00.000Z" {
		t.Fatalf("unexpected request %+v", request)
	}
}

func TestReadRequestStartsEachPartitionAtItsOffset(t *testing.T) {
	request, err := readRequest(readFlags{offsets: []string{"0:1200", "2:37"}, count: 10}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request, client.ReadRecordsRequest{Offsets: map[int]int64{0: 1200, 2: 37}, Limit: 10}) {
		t.Fatalf("unexpected request %+v", request)
	}
}

func TestReadRequestResumesFromTheOffsetsAReadEndedWith(t *testing.T) {
	ended := formatPositions(map[int]int64{10: 3, 2: 8, 0: 42})
	request, err := readRequest(readFlags{offsets: strings.Split(ended, ",")}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request.Offsets, map[int]int64{0: 42, 2: 8, 10: 3}) {
		t.Fatalf("unexpected offsets %v", request.Offsets)
	}
}

func TestReadRequestRefusesOffsetsItCanNotRead(t *testing.T) {
	exclusive := "--offset can not be combined with --from or -p: it names the partitions to read and where to start"
	for _, refused := range []struct {
		flags    readFlags
		expected string
	}{
		{readFlags{offsets: []string{"0:5"}, from: "beginning"}, exclusive},
		{readFlags{offsets: []string{"0:5"}, partitions: []int{0}}, exclusive},
		{readFlags{offsets: []string{"5"}}, "--offset 5 is not partition:offset, such as 0:1200"},
		{readFlags{offsets: []string{"0:-1"}}, "--offset 0:-1 is not partition:offset, such as 0:1200"},
		{readFlags{offsets: []string{"0:1", "0:2"}}, "--offset names partition 0 twice"},
	} {
		if _, err := readRequest(refused.flags, time.Now()); err == nil || err.Error() != refused.expected {
			t.Errorf("readRequest(%+v) = %v, expected %q", refused.flags, err, refused.expected)
		}
	}
}

func TestReadRequestRefusesZeroOrNegativeCounts(t *testing.T) {
	for flags, expected := range map[*readFlags]string{
		{last: 0, lastSet: true}:              "--last 0 is not a positive number of records",
		{last: -3, lastSet: true}:             "--last -3 is not a positive number of records",
		{count: 0, countSet: true}:            "-c 0 is not a positive number of records",
		{count: 0, countSet: true, all: true}: "-c 0 is not a positive number of records",
	} {
		if _, err := readRequest(*flags, time.Now()); err == nil || err.Error() != expected {
			t.Errorf("%+v: expected %q, got %v", *flags, expected, err)
		}
	}
}

const truncatedRecord = `{"event":"record","topic":"orders","partition":2,"offset":9,"key":{"type":"string","data":"big"},"value":{"type":"string","data":"","size":131072,"truncated":true},"headers":[]}`

func TestConsumeWarnsOfAValueOverConsolesSizeLimit(t *testing.T) {
	out, status, err := runConsume(t, consumeOutput{}, stringRecord, truncatedRecord, endEvent)
	if err != nil {
		t.Fatal(err)
	}
	if out != "paid\n\n" {
		t.Fatalf("unexpected output %q", out)
	}
	if !strings.HasPrefix(status, "% Partition 2 offset 9: the value (131072 bytes) is over the size limit, it was not returned\n") ||
		!strings.HasSuffix(status, "% 1 record was over the size limit, printed without the data: read them with --max-payload-size, up to 16MB\n") {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestConsumeCountsTheCutRecordsEvenWhenQuiet(t *testing.T) {
	out, status, err := runConsume(t, consumeOutput{quiet: true, jsonLines: true}, truncatedRecord, truncatedRecord, endEvent)
	if err != nil {
		t.Fatal(err)
	}
	if out != truncatedRecord+"\n"+truncatedRecord+"\n" {
		t.Fatalf("unexpected output %q", out)
	}
	if status != "% 2 records were over the size limit, printed without the data: read them with --max-payload-size, up to 16MB\n" {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestReadRequestAsksForTheMaxPayloadSize(t *testing.T) {
	for value, expected := range map[string]int{"2MB": 2 << 20, "512kb": 512 << 10, "1 MiB": 1 << 20, "4096": 4096, "16MB": 16 << 20} {
		request, err := readRequest(readFlags{all: true, maxPayloadSize: value}, time.Now())
		if err != nil || request.MaxPayloadSize != expected {
			t.Errorf("%s: expected %d, got %d and %v", value, expected, request.MaxPayloadSize, err)
		}
	}
	for value, expected := range map[string]string{
		"17MB": "--max-payload-size 17MB is more than the 16MB Console returns per key or value",
		"0":    "--max-payload-size 0 is not a size, such as 512KB or 2MB",
		"big":  "--max-payload-size big is not a size, such as 512KB or 2MB",
	} {
		if _, err := readRequest(readFlags{all: true, maxPayloadSize: value}, time.Now()); err == nil || err.Error() != expected {
			t.Errorf("%s: expected %q, got %v", value, expected, err)
		}
	}
}

func TestConsumeKeepsTheMaxPayloadSizeInTheRequestsThatGoOn(t *testing.T) {
	stream := &requests{streams: [][]string{
		{`{"event":"end","reason":"maxRecords","count":10000,"positions":{"0":10000}}`},
		{`{"event":"end","reason":"until","count":3,"positions":{"0":10003}}`},
	}}
	err := consume(stream.read, client.ReadRecordsRequest{From: "earliest", MaxPayloadSize: 2 << 20}, time.Now(), consumeOutput{out: io.Discard, status: io.Discard})
	if err != nil || len(stream.sent) != 2 || stream.sent[1].MaxPayloadSize != 2<<20 {
		t.Fatalf("unexpected requests %+v or error %v", stream.sent, err)
	}
}
