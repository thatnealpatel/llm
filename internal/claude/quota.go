package claude

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"patel.codes/llm/internal/yetwork"
)

func updateWeeklyQuota(ctx context.Context, endpoint string, client *http.Client, raw []byte) {
	if endpoint == "" {
		return
	}
	var event struct {
		Info struct {
			Windows struct {
				SevenDay *struct {
					Utilization *float64 `json:"utilization"`
				} `json:"seven_day"`
			} `json:"unifiedWindows"`
		} `json:"rate_limit_info"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		slog.Error("claude: decode weekly quota", "err", err)
		return
	}
	if event.Info.Windows.SevenDay == nil {
		return
	}
	used := event.Info.Windows.SevenDay.Utilization
	if used == nil || *used < 0 || *used > 1 {
		slog.Error("claude: expected weekly quota utilization between 0 and 1")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	body := strings.NewReader(strconv.FormatFloat(*used*100, 'g', -1, 64))
	req, err := yetwork.NewRequest(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		slog.Warn("claude: build weekly quota request", "err", err)
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		slog.Warn("claude: publish weekly quota", "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		slog.Warn("claude: publish weekly quota", "err", resp.Status)
	}
}
