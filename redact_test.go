package msteamsclient

import (
	"bytes"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
)

func TestSetRedactMessageLogsParsing(t *testing.T) {
	var nilClient *Client
	nilClient.SetRedactMessageLogs("all")

	var buf bytes.Buffer

	c := New(Credentials{})
	c.rootLogger.SetOutput(&buf)
	c.rootLogger.SetLevel(logrus.WarnLevel)

	cases := []struct {
		in      string
		want    int32
		wantWrn bool
	}{
		{"", redactLevelOff, false},
		{"off", redactLevelOff, false},
		{"false", redactLevelOff, false},
		{"content", redactLevelContent, false},
		{"true", redactLevelContent, false},
		{"users", redactLevelUsers, false},
		{"all", redactLevelAll, false},
		{"invalid", redactLevelAll, true},
	}

	for _, tc := range cases {
		buf.Reset()
		c.SetRedactMessageLogs(tc.in)

		if got := c.redactLevel(); got != tc.want {
			t.Fatalf("SetRedactMessageLogs(%q) = %d, want %d", tc.in, got, tc.want)
		}

		hasWarn := strings.Contains(buf.String(), "Failed to parse specified redact-message-logs level")
		if hasWarn != tc.wantWrn {
			t.Fatalf("SetRedactMessageLogs(%q): warn=%v, want %v", tc.in, hasWarn, tc.wantWrn)
		}
	}
}

func TestTraceMessageAttachmentsRedaction(t *testing.T) {
	const (
		rawFiles = `[{"title":"confidential-payroll.xlsx","objectUrl":"https://contoso.sharepoint.com/payroll.xlsx"}]`
		imgName  = "private-diagram.png"
		imgURL   = "https://asm.teams.microsoft.com/img?token=tok123"
	)

	var buf bytes.Buffer

	c := New(Credentials{})
	c.rootLogger.SetOutput(&buf)
	c.rootLogger.SetLevel(logrus.TraceLevel)

	atts := []Attachment{{ID: "att-1", Name: imgName, ContentType: "image/png", Width: 640, Height: 480, URL: imgURL}}

	// "off": raw JSON & image fields preserved.
	c.SetRedactMessageLogs("off")
	c.traceMessageAttachments("m-1", rawFiles, atts)

	out := buf.String()
	if !strings.Contains(out, "confidential-payroll.xlsx") || !strings.Contains(out, imgName) || !strings.Contains(out, imgURL) {
		t.Fatalf("off level should preserve attachment trace: %s", out)
	}

	// "content": raw JSON, image name, and URL redacted; metadata kept.
	buf.Reset()
	c.SetRedactMessageLogs("content")
	c.traceMessageAttachments("m-1", rawFiles, atts)

	out = buf.String()
	for _, sensitive := range []string{"confidential-payroll.xlsx", "sharepoint.com", imgName, "tok123"} {
		if strings.Contains(out, sensitive) {
			t.Fatalf("content level leaked %q: %s", sensitive, out)
		}
	}

	if !strings.Contains(out, "Message m-1 properties.files: [redacted,") || !strings.Contains(out, `id="att-1"`) {
		t.Fatalf("content level should retain message/attachment IDs: %s", out)
	}
}

func TestTrouterFrameAndURLRedaction(t *testing.T) {
	const (
		rawFrame = "unhandled-confidential-frame-payload"
		rawEvent = `{"name":"trouter.connected","args":[{"note":"private-session"}]}`
		rawURL   = "/v1/users/ME/conversations/19:conv@thread.v2/messages?auth=query-val"
	)

	var buf bytes.Buffer

	c := New(Credentials{})
	c.rootLogger.SetOutput(&buf)
	c.rootLogger.SetLevel(logrus.TraceLevel)

	sess := &trouterSession{heartbeatSec: 30}

	// "off": query string still stripped on Trouter message URL; frame payload kept.
	c.SetRedactMessageLogs("off")
	_ = c.handleSocketIOFrame(t.Context(), sess, rawFrame)
	_ = c.handleTrouterMessageFrame(sess, `{"id":0,"method":"POST","url":"`+rawURL+`"}`)

	out := buf.String()
	if strings.Contains(out, "query-val") {
		t.Fatalf("off level leaked Trouter URL query string: %s", out)
	}

	if !strings.Contains(out, rawFrame) || !strings.Contains(out, "/v1/users/ME/conversations/19:conv@thread.v2/messages") {
		t.Fatalf("off level missing expected frame/path: %s", out)
	}

	// "content": raw frames redacted; path without query kept.
	buf.Reset()
	c.SetRedactMessageLogs("content")
	_ = c.handleSocketIOFrame(t.Context(), sess, rawFrame)
	_ = c.handleSocketIOFrame(t.Context(), sess, "6:::ack-payload-data")
	_ = c.handleSocketIOEventFrame(t.Context(), sess, "", rawEvent)
	_ = c.handleTrouterMessageFrame(sess, `{"id":0,"method":"POST","url":"`+rawURL+`"}`)

	out = buf.String()
	for _, sensitive := range []string{rawFrame, "ack-payload-data", "private-session", "query-val"} {
		if strings.Contains(out, sensitive) {
			t.Fatalf("content level leaked %q: %s", sensitive, out)
		}
	}

	// "all": Trouter URL path also redacted.
	buf.Reset()
	c.SetRedactMessageLogs("all")
	_ = c.handleTrouterMessageFrame(sess, `{"id":0,"method":"POST","url":"`+rawURL+`"}`)

	out = buf.String()
	if strings.Contains(out, "19:conv@thread.v2") || !strings.Contains(out, "url=[redacted,") {
		t.Fatalf("all level should redact Trouter URL path: %s", out)
	}
}

func TestSanitizeRequestErrorAndAPILogTransportRedaction(t *testing.T) {
	uErr := &url.Error{
		Op:  "Get",
		URL: "https://trouter.teams.microsoft.com/socket.io/1/?surl=connect-param-tok&epid=ep1",
		Err: errors.New("connection reset by peer"),
	}

	clean := sanitizeRequestError(uErr)
	if strings.Contains(clean.Error(), "connect-param-tok") || strings.Contains(clean.Error(), "epid=") {
		t.Fatalf("sanitizeRequestError leaked query params: %v", clean)
	}

	if !strings.Contains(clean.Error(), "https://trouter.teams.microsoft.com/socket.io/1/") {
		t.Fatalf("sanitizeRequestError dropped base URL: %v", clean)
	}

	// Verify apiLogTransport observes live SetRedactMessageLogs toggles.
	var apiBuf bytes.Buffer

	c := New(Credentials{})
	c.rootAPILogger.SetOutput(&apiBuf)
	c.SetLogAPICalls("warn")
	c.SetRedactMessageLogs("content")

	tr := newAPILogTransport(msteamsRoundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("raw-proxy-err-body")
	}), c.apiLogger, &c.apiStats)
	tr.redactLogs = &c.redactLogs

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://teams.microsoft.com/v1/users/ME", nil)

	resp, _ := tr.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	if strings.Contains(apiBuf.String(), "raw-proxy-err-body") || !strings.Contains(apiBuf.String(), "[redacted,") {
		t.Fatalf("apiLogTransport did not redact error: %s", apiBuf.String())
	}
}

type msteamsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f msteamsRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
