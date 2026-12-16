package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/conduktor/ctl/pkg/client"
)

type writeRecorder struct {
	requests []client.WriteRecordsRequest
	refuse   func(batch int) error
}

func (recorder *writeRecorder) write(request client.WriteRecordsRequest) (client.WriteRecordsResponse, error) {
	recorder.requests = append(recorder.requests, request)
	if recorder.refuse != nil {
		if err := recorder.refuse(len(recorder.requests)); err != nil {
			return client.WriteRecordsResponse{}, err
		}
	}
	results := make([]client.WrittenRecord, len(request.Records))
	for i := range request.Records {
		partition, offset := 0, int64(i)
		results[i] = client.WrittenRecord{Index: i, Partition: &partition, Offset: &offset, Value: client.WrittenPayload{Type: "string"}}
		if request.DryRun {
			results[i].Partition, results[i].Offset = nil, nil
		}
	}
	return client.WriteRecordsResponse{Results: results}, nil
}

func (recorder *writeRecorder) records() []string {
	var records []string
	for _, request := range recorder.requests {
		for _, record := range request.Records {
			records = append(records, string(record))
		}
	}
	return records
}

func runProduce(t *testing.T, input string, encoder recordEncoder, output produceOutput, recorder *writeRecorder) (string, string, error) {
	t.Helper()
	var out, status bytes.Buffer
	output.out, output.status, output.topic = &out, &status, "orders"
	err := produce(strings.NewReader(input), encoder.encode, recorder.write, output)
	return out.String(), status.String(), err
}

func TestProduceWritesEachLineAsAStringOrJSONValue(t *testing.T) {
	recorder := &writeRecorder{}
	_, status, err := runProduce(t, "paid\n{\"id\": 1}\n\n[1,2]\n", recordEncoder{}, produceOutput{}, recorder)
	if err != nil {
		t.Fatal(err)
	}
	expected := []string{`{"value":{"data":"paid"}}`, `{"value":{"data":{"id":1}}}`, `{"value":{"data":""}}`, `{"value":{"data":[1,2]}}`}
	if got := recorder.records(); strings.Join(got, "\n") != strings.Join(expected, "\n") {
		t.Fatalf("unexpected records %v", got)
	}
	if status != "% Produced 4 records to orders (1 batch)\n" {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestProduceAddsTheKeyHeadersAndPartition(t *testing.T) {
	key, partition := "k1", 2
	headers, _ := parseHeaders([]string{"source=cli", "trace=a=b"})
	recorder := &writeRecorder{}
	if _, _, err := runProduce(t, "hello\n", recordEncoder{key: &key, headers: headers, partition: &partition}, produceOutput{}, recorder); err != nil {
		t.Fatal(err)
	}
	expected := `{"key":{"data":"k1"},"value":{"data":"hello"},"headers":[{"name":"source","value":"cli","encoding":"utf8"},{"name":"trace","value":"a=b","encoding":"utf8"}],"partition":2}`
	if got := recorder.records(); len(got) != 1 || got[0] != expected {
		t.Fatalf("unexpected records %v", got)
	}
}

func TestProduceSplitsTheKeyAtTheFirstDelimiter(t *testing.T) {
	recorder := &writeRecorder{}
	if _, _, err := runProduce(t, "user-1,{\"age\":3},x\nno-delimiter\n", recordEncoder{keyDelimiter: ","}, produceOutput{}, recorder); err != nil {
		t.Fatal(err)
	}
	expected := []string{`{"key":{"data":"user-1"},"value":{"data":"{\"age\":3},x"}}`, `{"value":{"data":"no-delimiter"}}`}
	if got := recorder.records(); strings.Join(got, "\n") != strings.Join(expected, "\n") {
		t.Fatalf("unexpected records %v", got)
	}
}

func TestProduceSendsJLinesAsTheyAre(t *testing.T) {
	record := `{"event":"record","partition":1,"offset":7,"value":{"type":"json","data":{"id":1}}}`
	recorder := &writeRecorder{}
	if _, _, err := runProduce(t, record+"\n\n", recordEncoder{jsonLines: true}, produceOutput{jsonLines: true}, recorder); err != nil {
		t.Fatal(err)
	}
	if got := recorder.records(); len(got) != 1 || got[0] != record {
		t.Fatalf("unexpected records %v", got)
	}
}

func TestProduceRefusesAJLineThatIsNotAnObjectBeforeWriting(t *testing.T) {
	recorder := &writeRecorder{}
	_, _, err := runProduce(t, "{\"value\":{\"data\":1}}\nhello\n", recordEncoder{jsonLines: true}, produceOutput{}, recorder)
	if err == nil || !strings.HasPrefix(err.Error(), "line 2: not a JSON object") || len(recorder.requests) != 0 {
		t.Fatalf("unexpected result %v after %d writes", err, len(recorder.requests))
	}
}

func TestProduceAcceptsAKeylessTombstoneAsConsumeJPrintsIt(t *testing.T) {
	record := `{"event":"record","topic":"customers","partition":0,"offset":3,"timestamp":"2026-12-09T12:00:00Z","headers":[]}`
	recorder := &writeRecorder{}
	if _, _, err := runProduce(t, record+"\n", recordEncoder{jsonLines: true}, produceOutput{}, recorder); err != nil {
		t.Fatal(err)
	}
	if got := recorder.records(); len(got) != 1 || got[0] != record {
		t.Fatalf("unexpected records %v", got)
	}
}

func TestProduceAcceptsAJLineWithOnlyAKey(t *testing.T) {
	record := `{"key":{"data":"C0001"}}`
	recorder := &writeRecorder{}
	if _, _, err := runProduce(t, record+"\n", recordEncoder{jsonLines: true}, produceOutput{}, recorder); err != nil {
		t.Fatal(err)
	}
	if got := recorder.records(); len(got) != 1 || got[0] != record {
		t.Fatalf("unexpected records %v", got)
	}
}

func TestProduceRefusesAJLineWithoutKeyOrValueBeforeWriting(t *testing.T) {
	recorder := &writeRecorder{}
	_, _, err := runProduce(t, "{\"value\":{\"data\":1}}\n{\"customerId\":\"C0001\",\"tier\":\"gold\"}\n", recordEncoder{jsonLines: true}, produceOutput{}, recorder)
	if err == nil || !strings.HasPrefix(err.Error(), "line 2: no key and no value") || len(recorder.requests) != 0 {
		t.Fatalf("unexpected result %v after %d writes", err, len(recorder.requests))
	}
}

func TestProduceSendsBatchesOf500Records(t *testing.T) {
	recorder := &writeRecorder{}
	_, status, err := runProduce(t, strings.Repeat("x\n", 1001), recordEncoder{}, produceOutput{}, recorder)
	if err != nil {
		t.Fatal(err)
	}
	if len(recorder.requests) != 3 || len(recorder.requests[0].Records) != 500 || len(recorder.requests[2].Records) != 1 {
		t.Fatalf("unexpected batches %d", len(recorder.requests))
	}
	if status != "% Produced 1001 records to orders (3 batches)\n" {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestProduceKeepsEachBatchUnderConsolesSizeLimit(t *testing.T) {
	recorder := &writeRecorder{}
	line := strings.Repeat("a", 2*1024*1024)
	if _, _, err := runProduce(t, strings.Repeat(line+"\n", 3), recordEncoder{}, produceOutput{}, recorder); err != nil {
		t.Fatal(err)
	}
	if len(recorder.requests) != 2 || len(recorder.requests[0].Records) != 2 {
		t.Fatalf("expected batches of 2 then 1 records, got %d batches", len(recorder.requests))
	}
	for _, request := range recorder.requests {
		if body, _ := json.Marshal(request); len(body) > maxBytesPerWrite {
			t.Fatalf("a batch takes %d bytes", len(body))
		}
	}
}

func TestProduceRefusesARecordLargerThanAWrite(t *testing.T) {
	recorder := &writeRecorder{}
	_, _, err := runProduce(t, strings.Repeat("a", maxBytesPerWrite)+"\n", recordEncoder{}, produceOutput{}, recorder)
	if err == nil || !strings.HasPrefix(err.Error(), "line 1: the record takes") || len(recorder.requests) != 0 {
		t.Fatalf("unexpected result %v", err)
	}
}

func TestProduceRefusesALineLongerThanItCanRead(t *testing.T) {
	recorder := &writeRecorder{}
	_, _, err := runProduce(t, "a\n"+strings.Repeat("a", maxInputLine+1)+"\n", recordEncoder{}, produceOutput{}, recorder)
	if err == nil || !strings.HasPrefix(err.Error(), "line 2: the record takes more than") {
		t.Fatalf("unexpected result %v", err)
	}
}

func refuseBatch(number int, err error) *writeRecorder {
	return &writeRecorder{refuse: func(batch int) error {
		if batch == number {
			return err
		}
		return nil
	}}
}

func TestProduceNamesTheRefusedBatchAndWhatWasWrittenBefore(t *testing.T) {
	refused := &client.HTTPError{Status: 413, Message: "Payload too large"}
	_, status, err := runProduce(t, strings.Repeat("x\n", 600), recordEncoder{}, produceOutput{}, refuseBatch(2, refused))
	if !errors.Is(err, refused) || err.Error() != "batch 2 (lines 501 to 600) was not written: 413 Payload too large" {
		t.Fatalf("unexpected error %v", err)
	}
	if status != "% Produced 500 records to orders before the error\n" {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestProduceNamesTheRefusedRecordByItsInputLine(t *testing.T) {
	index := 202
	refused := &client.HTTPError{Status: 422, Message: "Record 202 can not be written: value: boom", Index: &index, Reason: "value: boom"}
	_, _, err := runProduce(t, strings.Repeat("x\n", 1000), recordEncoder{}, produceOutput{}, refuseBatch(2, refused))
	if !errors.Is(err, refused) || err.Error() != "line 703 can not be written (422): value: boom; nothing of batch 2 (lines 501 to 1000) was written" {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestProduceCountsTheBlankLinesItSkipsWithJ(t *testing.T) {
	index := 1
	refused := &client.HTTPError{Status: 422, Index: &index, Reason: "value: boom"}
	input := `{"value":{"data":1}}` + "\n\n" + `{"value":{"data":2}}` + "\n"
	_, _, err := runProduce(t, input, recordEncoder{jsonLines: true}, produceOutput{jsonLines: true}, refuseBatch(1, refused))
	if err == nil || !strings.HasPrefix(err.Error(), "line 3 can not be written (422): value: boom;") {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestProduceSaysABatchThatFailedInKafkaMayBePartlyWritten(t *testing.T) {
	failed := &client.HTTPError{Status: 500, Message: "Failed to produce message: The message is 2097240 bytes when serialized which is larger than 1048576"}
	_, status, err := runProduce(t, "small\nbig\nsmall\n", recordEncoder{}, produceOutput{}, refuseBatch(1, failed))
	if !errors.Is(err, failed) || !strings.HasPrefix(err.Error(), "batch 1 (lines 1 to 3) may be partly written, check the topic before writing it again: 500 Failed to produce message") {
		t.Fatalf("unexpected error %v", err)
	}
	if status != "% Produced 0 records to orders before the error, and maybe part of the batch that failed\n" {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestProduceDryRunWritesNothing(t *testing.T) {
	recorder := &writeRecorder{}
	_, status, err := runProduce(t, "a\nb\n", recordEncoder{}, produceOutput{dryRun: true}, recorder)
	if err != nil || !recorder.requests[0].DryRun {
		t.Fatalf("expected a dry run, got %v", err)
	}
	if status != "% Dry run: 2 records valid (1 batch), nothing written\n" {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestProduceReportsWhereEachRecordWent(t *testing.T) {
	out, _, err := runProduce(t, "a\nb\n", recordEncoder{}, produceOutput{report: true}, &writeRecorder{})
	if err != nil {
		t.Fatal(err)
	}
	if out != "orders [0] @ 0 (value: string)\norders [0] @ 1 (value: string)\n" {
		t.Fatalf("unexpected report %q", out)
	}
	out, _, _ = runProduce(t, "a\n", recordEncoder{}, produceOutput{report: true, jsonLines: true, dryRun: true}, &writeRecorder{})
	if out != `{"index":0,"key":{},"value":{"type":"string"}}`+"\n" {
		t.Fatalf("unexpected JSON report %q", out)
	}
}

func TestProduceReportsTheSchemaEachPayloadWasWrittenWith(t *testing.T) {
	partition, offset := 0, int64(7)
	named := client.WrittenRecord{Partition: &partition, Offset: &offset,
		Key:   client.WrittenPayload{Type: "avro", Schema: &client.PayloadSchema{ID: "9a0f7c31-d4e2-5b68-1122-334455667788"}},
		Value: client.WrittenPayload{Type: "avro", Schema: &client.PayloadSchema{ID: "4", Subject: "orders-value", Version: 3}},
	}
	var out bytes.Buffer
	produceOutput{out: &out, topic: "orders", report: true}.printResult(named)
	if out.String() != "orders [0] @ 7 (key: avro, schema id 9a0f7c31-d4e2-5b68-1122-334455667788; value: avro, schema orders-value v3 (id 4))\n" {
		t.Fatalf("unexpected report %q", out.String())
	}
	out.Reset()
	produceOutput{out: &out, topic: "orders", report: true, jsonLines: true}.printResult(named)
	if !strings.Contains(out.String(), `"schema":{"id":"4","subject":"orders-value","version":3}`) {
		t.Fatalf("unexpected JSON report %q", out.String())
	}
}

func TestProduceWritesATombstoneWithANullValue(t *testing.T) {
	key := "user-42"
	recorder := &writeRecorder{}
	if _, _, err := runProduce(t, "\n", recordEncoder{key: &key, tombstone: true}, produceOutput{}, recorder); err != nil {
		t.Fatal(err)
	}
	if got := recorder.records(); len(got) != 1 || got[0] != `{"key":{"data":"user-42"},"value":null}` {
		t.Fatalf("unexpected records %v", got)
	}
}

func TestParseHeadersRefusesAHeaderWithoutName(t *testing.T) {
	for _, header := range []string{"novalue", "=x"} {
		if _, err := parseHeaders([]string{header}); err == nil {
			t.Errorf("header %q should be refused", header)
		}
	}
}

func TestProduceRefusesAJLineConsoleCutWhenItWasRead(t *testing.T) {
	recorder := &writeRecorder{}
	input := `{"value":{"data":"a"}}` + "\n" + `{"event":"record","value":{"type":"string","data":"","size":131072,"truncated":true}}` + "\n"
	_, _, err := runProduce(t, input, recordEncoder{jsonLines: true}, produceOutput{jsonLines: true}, recorder)
	if err == nil || !strings.HasPrefix(err.Error(), "line 2: the value was over the size limit when it was read, so its data is missing: read it again with consume --max-payload-size") || len(recorder.requests) != 0 {
		t.Fatalf("unexpected error %v or requests %d", err, len(recorder.requests))
	}
}
