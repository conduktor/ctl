package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

const (
	stringRecord = `{"event":"record","topic":"orders","partition":0,"offset":41,"key":{"type":"string","data":"order-1"},"value":{"type":"string","data":"paid"},"headers":[]}`
	jsonRecord   = `{"event":"record","topic":"orders","partition":1,"offset":7,"value":{"type":"json","data":{"id":1,"tags":["a"]}},"headers":[]}`
	endEvent     = `{"event":"end","reason":"endOfTopic","count":2,"positions":{"10":3,"2":8,"0":42}}`
)

func events(lines ...string) func(func([]byte) error) error {
	return func(onEvent func([]byte) error) error {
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
	err := consume(events(lines...), output)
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
	if status != "% Reached end of topic: 2 records, next offsets 0:42 2:8 10:3\n" {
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
	err := consume(func(func([]byte) error) error { return refused }, consumeOutput{})
	if !errors.Is(err, refused) {
		t.Fatalf("unexpected error %v", err)
	}
}

func TestStartPositionAcceptsKcatNames(t *testing.T) {
	for from, expected := range map[string]string{"beginning": "earliest", "earliest": "earliest", "": "", "2026-01-01T00:00:00Z": "2026-01-01T00:00:00Z"} {
		if got, err := startPosition(from); err != nil || got != expected {
			t.Errorf("startPosition(%q) = %q, %v, expected %q", from, got, err, expected)
		}
	}
}

func TestStartPositionRefusesTheEndOfTheTopic(t *testing.T) {
	for _, from := range []string{"end", "latest"} {
		if _, err := startPosition(from); err == nil {
			t.Errorf("startPosition(%q) should be refused", from)
		}
	}
}

func TestConsumeWarnsAtConsolesLimitEvenWhenQuiet(t *testing.T) {
	capped := `{"event":"end","reason":"limitReached","count":10000,"positions":{"0":10000}}`
	_, status, err := runConsume(t, consumeOutput{quiet: true}, stringRecord, capped)
	if err != nil {
		t.Fatal(err)
	}
	if status != "% Stopped at Console's limit of 10000 records per read, the topic may have more\n" {
		t.Fatalf("unexpected status %q", status)
	}
}
