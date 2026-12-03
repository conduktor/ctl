package client

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
)

type ReadRecordsRequest struct {
	Partitions []int  `json:"partitions,omitempty"`
	From       string `json:"from,omitempty"`
	Until      string `json:"until,omitempty"`
}

// HTTPError is a refusal answered before the first record, with the status and the API's error message.
type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%d %s", e.Status, e.Message)
}

func httpErrorFromBody(status int, body []byte) *HTTPError {
	var apiError APIError
	if err := json.Unmarshal(body, &apiError); err != nil || apiError.Title == "" {
		return &HTTPError{status, string(body)}
	}
	message := apiError.Title
	if apiError.Msg != "" && apiError.Msg != apiError.Title {
		message += ": " + apiError.Msg
	}
	return &HTTPError{status, message}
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
