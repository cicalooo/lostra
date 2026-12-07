package basalt

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// Snapshot is the subset of Basalt's /metrics JSON (also the /api/state/stream frame) lostra uses.
type Snapshot struct {
	Engine struct {
		Model       string `json:"model"`
		MaxContext  int    `json:"max_context"`
		ExpertSlots *int   `json:"expert_slots"`
		ExpertTotal *int   `json:"expert_total"`
	} `json:"engine"`
	Live struct {
		State  string   `json:"state"` // starting|loading|reading|generating|idle|asleep|unloaded
		TokS   *float64 `json:"tok_s"`
		Phase  *string  `json:"phase"`
		Queued int      `json:"queued"`
		Slots  *struct {
			Total      int `json:"total"`
			Active     int `json:"active"`
			QueueDepth int `json:"queue_depth"`
		} `json:"slots"`
		PrefillTokSMean *float64 `json:"prefill_tok_s_mean"`
		Load            *struct {
			Kind    string   `json:"kind"`
			Percent *float64 `json:"percent"`
			GiB     *float64 `json:"gib"`
		} `json:"load"`
	} `json:"live"`
	Requests []RequestStat `json:"requests"`
	Hardware struct {
		GPUs     []GPUStat `json:"gpus"`
		CPU      *float64  `json:"cpu"`
		RAMUsed  *int64    `json:"ram_used"`
		RAMTotal *int64    `json:"ram_total"`
	} `json:"hardware"`
}

// RequestStat is one finished request in /metrics requests[] (newest first).
type RequestStat struct {
	ID             string   `json:"id"`
	TTFT           *float64 `json:"ttft_s"`
	HitRate        *float64 `json:"hit_rate"`
	PCIeShare      *float64 `json:"pcie_share"`
	DecodeTokS     *float64 `json:"decode_tok_s"`
	DraftsOffered  *int     `json:"drafts_offered"`
	DraftsAccepted *int     `json:"drafts_accepted"`
}

// GPUStat is one card in hardware.gpus (memory in bytes).
type GPUStat struct {
	Index    int      `json:"index"`
	Name     string   `json:"name"`
	Util     *float64 `json:"util"`
	MemUsed  *int64   `json:"mem_used"`
	MemTotal *int64   `json:"mem_total"`
	Temp     *float64 `json:"temp"`
	Power    *float64 `json:"power"`
}

// WatchState streams /api/state/stream snapshots to fn until ctx ends. It
// reconnects with backoff, and falls back to polling /metrics every second
// when the stream is refused (Basalt allows at most 8 UI streams).
func (c *Client) WatchState(ctx context.Context, fn func(Snapshot)) {
	backoff := time.Second
	for ctx.Err() == nil {
		err := c.streamState(ctx, fn)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			// poll once so the UI keeps moving while the stream is unavailable
			if s, perr := c.Metrics(ctx); perr == nil {
				fn(s)
				backoff = time.Second
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

func (c *Client) streamState(ctx context.Context, fn func(Snapshot)) error {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/state/stream", nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return parseAPIError(resp.StatusCode, data)
	}
	sr := newSSEReader(resp.Body)
	for {
		ev, err := sr.Next()
		if err != nil {
			return err
		}
		if ev.Comment || len(ev.Data) == 0 {
			continue
		}
		var s Snapshot
		if json.Unmarshal(ev.Data, &s) == nil {
			fn(s)
		}
	}
}
