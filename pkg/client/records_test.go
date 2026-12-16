package client

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"

	"github.com/jarcoal/httpmock"
)

func recordsTestClient(t *testing.T) *Client {
	t.Helper()
	client, err := Make(APIParameter{APIKey: "aToken", BaseURL: "http://baseUrl"})
	if err != nil {
		t.Fatal(err)
	}
	client.setAuthMethodFromEnvIfNeeded()
	httpmock.ActivateNonDefault(client.client.GetClient())
	t.Cleanup(httpmock.DeactivateAndReset)
	return client
}

func TestReadRecordsHandsOverEachLineInOrder(t *testing.T) {
	client := recordsTestClient(t)
	body := `{"event":"record","partition":0,"offset":1}` + "\n" +
		"\n" +
		`{"event":"end","reason":"endOfTopic","count":1,"positions":{"0":2}}` + "\n"
	httpmock.RegisterResponder("POST", "http://baseUrl/api/public/kafka/v2/cluster/local/topic/my%20topic/records/read",
		func(req *http.Request) (*http.Response, error) {
			if req.Header.Get("Accept") != "application/x-ndjson" {
				t.Errorf("unexpected Accept header %q", req.Header.Get("Accept"))
			}
			return httpmock.NewStringResponse(200, body), nil
		})

	var lines []string
	err := client.ReadRecords("local", "my topic", ReadRecordsRequest{From: "earliest"}, func(line []byte) error {
		lines = append(lines, string(line))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || lines[0] != `{"event":"record","partition":0,"offset":1}` {
		t.Fatalf("unexpected events: %v", lines)
	}
}

func TestReadRecordsSendsOnlyTheFieldsThatAreSet(t *testing.T) {
	client := recordsTestClient(t)
	httpmock.RegisterMatcherResponder("POST", "http://baseUrl/api/public/kafka/v2/cluster/local/topic/orders/records/read",
		httpmock.BodyContainsString(`{"partitions":[0,2],"from":"latest"}`),
		httpmock.NewStringResponder(200, `{"event":"end","reason":"endOfTopic","count":0,"positions":{}}`))

	var lines int
	err := client.ReadRecords("local", "orders", ReadRecordsRequest{Partitions: []int{0, 2}, From: "latest"}, func([]byte) error {
		lines++
		return nil
	})
	if err != nil || lines != 1 {
		t.Fatalf("expected the end event, got %d lines and %v", lines, err)
	}
}

func TestReadRecordsReturnsTheRefusalAsAnHTTPError(t *testing.T) {
	refusals := []struct {
		status   int
		body     string
		expected string
	}{
		{401, `{"title":"Unauthorized","msg":"Invalid token"}`, "Unauthorized: Invalid token"},
		{403, `{"title":"Forbidden","msg":"Cannot read topic orders"}`, "Forbidden: Cannot read topic orders"},
	}
	for _, refusal := range refusals {
		t.Run(strconv.Itoa(refusal.status), func(t *testing.T) {
			client := recordsTestClient(t)
			httpmock.RegisterResponder("POST", "http://baseUrl/api/public/kafka/v2/cluster/local/topic/orders/records/read",
				httpmock.NewStringResponder(refusal.status, refusal.body))

			events := 0
			err := client.ReadRecords("local", "orders", ReadRecordsRequest{}, func([]byte) error {
				events++
				return nil
			})
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) || httpErr.Status != refusal.status || httpErr.Message != refusal.expected || events != 0 {
				t.Fatalf("unexpected result: %v after %d events", err, events)
			}
		})
	}
}

func TestReadRecordsKeepsANonJSONRefusalAsIs(t *testing.T) {
	client := recordsTestClient(t)
	httpmock.RegisterResponder("POST", "http://baseUrl/api/public/kafka/v2/cluster/local/topic/orders/records/read",
		httpmock.NewStringResponder(502, "Bad Gateway"))

	err := client.ReadRecords("local", "orders", ReadRecordsRequest{}, func([]byte) error { return nil })
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != 502 || httpErr.Message != "Bad Gateway" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestReadRecordsStopsWhenTheHandlerFails(t *testing.T) {
	client := recordsTestClient(t)
	httpmock.RegisterResponder("POST", "http://baseUrl/api/public/kafka/v2/cluster/local/topic/orders/records/read",
		httpmock.NewStringResponder(200, "{\"event\":\"record\"}\n{\"event\":\"record\"}\n"))

	stop := errors.New("stop")
	calls := 0
	err := client.ReadRecords("local", "orders", ReadRecordsRequest{}, func([]byte) error {
		calls++
		return stop
	})
	if !errors.Is(err, stop) || calls != 1 {
		t.Fatalf("expected to stop after the first event, got %d calls and %v", calls, err)
	}
}

func TestWriteRecordsSendsTheBatchAndReadsTheResults(t *testing.T) {
	client := recordsTestClient(t)
	httpmock.RegisterMatcherResponder("POST", "http://baseUrl/api/public/kafka/v2/cluster/local/topic/orders/records",
		httpmock.BodyContainsString(`{"records":[{"value":{"data":"paid"}}],"dryRun":true}`),
		httpmock.NewStringResponder(200, `{"results":[{"index":0,"key":{},"value":{"type":"avro","schema":{"id":"4","subject":"orders-value","version":3}}}]}`))

	response, err := client.WriteRecords("local", "orders", WriteRecordsRequest{Records: []json.RawMessage{json.RawMessage(`{"value":{"data":"paid"}}`)}, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Results) != 1 || response.Results[0].Partition != nil || *response.Results[0].Value.Schema != (PayloadSchema{ID: "4", Subject: "orders-value", Version: 3}) {
		t.Fatalf("unexpected response %+v", response)
	}
}

func TestWriteRecordsReturnsTheRefusalAsAnHTTPError(t *testing.T) {
	client := recordsTestClient(t)
	httpmock.RegisterResponder("POST", "http://baseUrl/api/public/kafka/v2/cluster/local/topic/orders/records",
		httpmock.NewStringResponder(422, `{"title":"Record 1 can not be written","msg":"value: boom","index":1}`))

	_, err := client.WriteRecords("local", "orders", WriteRecordsRequest{Records: []json.RawMessage{json.RawMessage(`{}`)}})
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != 422 || httpErr.Message != "Record 1 can not be written: value: boom" ||
		httpErr.Index == nil || *httpErr.Index != 1 || httpErr.Reason != "value: boom" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWriteRecordsSendsRecordsWithoutEscapingThem(t *testing.T) {
	client := recordsTestClient(t)
	httpmock.RegisterMatcherResponder("POST", "http://baseUrl/api/public/kafka/v2/cluster/local/topic/orders/records",
		httpmock.BodyContainsString(`{"records":[{"value":{"data":"<a href=\"?x=1&y=2\">"}}]}`),
		httpmock.NewStringResponder(200, `{"results":[]}`))

	record := json.RawMessage(`{"value":{"data":"<a href=\"?x=1&y=2\">"}}`)
	if _, err := client.WriteRecords("local", "orders", WriteRecordsRequest{Records: []json.RawMessage{record}}); err != nil {
		t.Fatal(err)
	}
}
