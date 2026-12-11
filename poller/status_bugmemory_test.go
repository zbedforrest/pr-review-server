package poller

import (
	"bytes"
	"log"
	"testing"
	"time"

	"pr-review-server/config"

	"github.com/stretchr/testify/assert"
)

func TestGetSecondsUntilNextPoll_ReturnsZeroWhenPollingDisabled(t *testing.T) {
	p := &Poller{
		cfg: &config.Config{
			PollingInterval: time.Minute,
			DisablePolling:  true,
		},
		tickerStartTime: time.Now().Add(-10 * time.Second),
	}

	assert.Equal(t, 0, p.GetSecondsUntilNextPoll())
}

func TestLoadBugMemory_WarnsWhenObjectSetWithoutBucket(t *testing.T) {
	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() {
		log.SetOutput(origOut)
	})

	p := New(&config.Config{
		BugMemoryObject: "bug-memory.json",
	}, nil, nil, nil)

	assert.Nil(t, p.bugMemory)
	logged := buf.String()
	assert.Contains(t, logged, "[BUGMEM]")
	assert.Contains(t, logged, "WARN")
	assert.Contains(t, logged, "bug-memory.json")
}
