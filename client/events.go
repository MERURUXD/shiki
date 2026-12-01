package client

import (
	"bufio"
	"context"
	"encoding/json"
	"strings"

	"github.com/MERURUXD/shiki/api"
)

// Events subscribes to the user's server events. It returns once the
// subscription is live, so nothing that happens after it returns is missed.
// The channel closes when ctx ends, the stream breaks or it carries an
// event this client cannot read; the caller should then reload what it
// shows and subscribe again.
func (c *Client) Events(ctx context.Context) (<-chan api.Event, error) {
	resp, err := c.stream(ctx, "/api/v1/events")
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	// The server opens with a comment once the subscription exists.
	if !sc.Scan() {
		resp.Body.Close()
		if err := sc.Err(); err != nil {
			return nil, err
		}
		return nil, &Error{Status: resp.StatusCode, Code: api.CodeInternal, Message: "event stream closed"}
	}
	out := make(chan api.Event)
	go func() {
		defer close(out)
		defer resp.Body.Close()
		var data strings.Builder
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if data.Len() > 0 {
					var ev api.Event
					if json.Unmarshal([]byte(data.String()), &ev) != nil {
						return
					}
					select {
					case out <- ev:
					case <-ctx.Done():
						return
					}
					data.Reset()
				}
			case strings.HasPrefix(line, "data:"):
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
	}()
	return out, nil
}
