package client

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
)

type ReadRecordsRequest struct {
	Partitions   []int         `json:"partitions,omitempty"`
	From         string        `json:"from,omitempty"`
	Until        string        `json:"until,omitempty"`
	Offsets      map[int]int64 `json:"offsets,omitempty"`
	Limit        int           `json:"limit,omitempty"`
	Last         int           `json:"last,omitempty"`
	PerPartition bool          `json:"perPartition,omitempty"`
	// MaxPayloadSize is the largest key or value Console returns whole, in bytes; Console's own limit when 0. A Console older than the
	// field ignores it.
	MaxPayloadSize int `json:"maxPayloadSize,omitempty"`
}

// HTTPError is a refusal answered before the first record, with the status and the API's error message. A write refused for one of
// its records has the Index of that record in the request, and the Reason it can not be written.
type HTTPError struct {
	Status  int
	Message string
	Index   *int
	Reason  string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%d %s", e.Status, e.Message)
}

func httpErrorFromBody(status int, body []byte) *HTTPError {
	var apiError struct {
		APIError
		Index *int `json:"index"`
	}
	if err := json.Unmarshal(body, &apiError); err != nil || apiError.Title == "" {
		return &HTTPError{Status: status, Message: string(body)}
	}
	message := apiError.Title
	if apiError.Msg != "" && apiError.Msg != apiError.Title {
		message += ": " + apiError.Msg
	}
	return &HTTPError{Status: status, Message: message, Index: apiError.Index, Reason: apiError.Msg}
}

func (client *Client) recordsURL(cluster, topic string) string {
	return fmt.Sprintf("%s/public/kafka/v2/cluster/%s/topic/%s/records", client.baseURL, url.PathEscape(cluster), url.PathEscape(topic))
}

// maxEventSize bounds one NDJSON line: a record event carries its key, value and headers, each up to the topic's max message size.
const maxEventSize = 16 * 1024 * 1024

// ReadRecords streams the NDJSON events of a read and hands each line to onEvent as it arrives, in order.
func (client *Client) ReadRecords(cluster, topic string, request ReadRecordsRequest, onEvent func([]byte) error) error {
	client.setAuthMethodFromEnvIfNeeded()
	resp, err := client.client.R().
		SetBody(request).
		SetHeader("Accept", "application/x-ndjson").
		SetDoNotParseResponse(true).
		Post(client.recordsURL(cluster, topic) + "/read")
	if err != nil {
		return err
	}
	body := resp.RawBody()
	defer body.Close()
	if resp.IsError() {
		raw, _ := io.ReadAll(body)
		return httpErrorFromBody(resp.StatusCode(), raw)
	}
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxEventSize)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		if err := onEvent(line); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// WriteRecordsRequest carries records already encoded as the API's RecordToWrite, so a record read with consume -J goes back as is.
type WriteRecordsRequest struct {
	Records []json.RawMessage `json:"records"`
	DryRun  bool              `json:"dryRun,omitempty"`
}

// WrittenPayload says how a key or a value was written; Type is empty for a null payload.
type WrittenPayload struct {
	Type   string         `json:"type,omitempty"`
	Schema *PayloadSchema `json:"schema,omitempty"`
}

// PayloadSchema is the registry schema a payload was written with: ID is the registry's own (a Confluent id or GUID, a Glue version id),
// Subject and Version are empty when the registry could not name it.
type PayloadSchema struct {
	ID      string `json:"id"`
	Subject string `json:"subject,omitempty"`
	Version int    `json:"version,omitempty"`
}

// WrittenRecord has no Partition, Offset or Timestamp on a dry run.
type WrittenRecord struct {
	Index     int            `json:"index"`
	Partition *int           `json:"partition,omitempty"`
	Offset    *int64         `json:"offset,omitempty"`
	Timestamp string         `json:"timestamp,omitempty"`
	Key       WrittenPayload `json:"key"`
	Value     WrittenPayload `json:"value"`
}

type WriteRecordsResponse struct {
	Results []WrittenRecord `json:"results"`
}

// WriteRecords writes one batch. Console validates the whole batch first, so a batch refused with a 4xx wrote nothing; a batch that
// fails while Kafka writes it, with a 5xx or no answer, may be partly written.
func (client *Client) WriteRecords(cluster, topic string, request WriteRecordsRequest) (WriteRecordsResponse, error) {
	client.setAuthMethodFromEnvIfNeeded()
	var response WriteRecordsResponse
	// Escaping <, > and & would grow the records past the size the batch was cut at.
	resp, err := client.client.R().
		SetJSONEscapeHTML(false).
		SetBody(request).
		Post(client.recordsURL(cluster, topic))
	if err != nil {
		return response, err
	}
	if resp.IsError() {
		return response, httpErrorFromBody(resp.StatusCode(), resp.Body())
	}
	err = json.Unmarshal(resp.Body(), &response)
	return response, err
}
