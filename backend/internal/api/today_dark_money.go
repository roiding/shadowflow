package api

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/roiding/shadowflow/internal/limitup"
)

type todayDarkMoneyData struct {
	Code       string     `json:"code"`
	Available  bool       `json:"available"`
	DarkMoney  *float64   `json:"dark_money,omitempty"`
	SnapshotAt *time.Time `json:"snapshot_at,omitempty"`
	FetchedAt  *time.Time `json:"fetched_at,omitempty"`
}

type todayDarkMoneyMeta struct {
	StockCode                 string     `json:"stock_code"`
	TradeDate                 string     `json:"trade_date"`
	At                        *time.Time `json:"at"`
	Status                    string     `json:"status"`
	Reason                    string     `json:"reason,omitempty"`
	LogicalReads              int        `json:"logical_reads"`
	LogicalQuoteWork          int        `json:"logical_quote_work"`
	PhysicalHTTPAttempts      *int       `json:"physical_http_attempts"`
	PhysicalHTTPAttemptsKnown bool       `json:"physical_http_attempts_known"`
	Error                     string     `json:"error,omitempty"`
}

func darkMoneyData(value limitup.LiveDarkMoney) todayDarkMoneyData {
	data := todayDarkMoneyData{Code: value.Code, Available: value.Available}
	if !value.Available {
		return data
	}
	darkMoney := value.DarkMoney
	snapshotAt := value.SnapshotAt
	fetchedAt := value.FetchedAt
	data.DarkMoney = &darkMoney
	data.SnapshotAt = &snapshotAt
	data.FetchedAt = &fetchedAt
	return data
}

// limitUpTodayDarkMoney is intentionally a separate, user-triggered endpoint.
// The ranking path never calls it automatically; one click reads one stock.
func (server *Server) limitUpTodayDarkMoney(response http.ResponseWriter, request *http.Request) {
	values := request.URL.Query()
	for key, entries := range values {
		if (key != "trade_date" && key != "at") || len(entries) != 1 {
			writeError(response, http.StatusBadRequest, "invalid_dark_money_request", "unsupported or repeated query parameter")
			return
		}
	}
	code := chi.URLParam(request, "code")
	if !limitup.ValidCode(code) {
		writeError(response, http.StatusBadRequest, "invalid_dark_money_request", "股票代码须为六位数字")
		return
	}
	tradeDate := values.Get("trade_date")
	if tradeDate == "" {
		tradeDate = time.Now().In(server.location).Format("2006-01-02")
	}
	parsedDate, err := time.ParseInLocation("2006-01-02", tradeDate, server.location)
	if err != nil || parsedDate.Format("2006-01-02") != tradeDate {
		writeError(response, http.StatusBadRequest, "invalid_dark_money_request", "trade_date 须为 YYYY-MM-DD")
		return
	}
	now := time.Now().In(server.location)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, server.location)
	if parsedDate.After(today) {
		writeError(response, http.StatusBadRequest, "invalid_dark_money_request", "trade_date 不能晚于当前交易日")
		return
	}
	at := now
	if raw := values.Get("at"); raw != "" {
		parsedAt, err := time.ParseInLocation("15:04", raw, server.location)
		if err != nil {
			writeError(response, http.StatusBadRequest, "invalid_dark_money_request", "at 须为 HH:MM")
			return
		}
		at = time.Date(parsedDate.Year(), parsedDate.Month(), parsedDate.Day(), parsedAt.Hour(), parsedAt.Minute(), 0, 0, server.location)
	} else if at.Format("2006-01-02") != tradeDate {
		writeError(response, http.StatusBadRequest, "invalid_dark_money_request", "查询历史交易日时必须提供 at 分钟数")
		return
	} else {
		at = latestCompletedDarkMoneyBucket(now)
		if at.IsZero() {
			writeJSON(response, http.StatusOK, envelope{
				Data: todayDarkMoneyData{Code: code},
				Meta: todayDarkMoneyMeta{
					StockCode: code, TradeDate: tradeDate, At: nil,
					Status: "unavailable", Reason: "before_first_completed_five_minute_bucket",
				},
			})
			return
		}
	}
	minutes := at.Hour()*60 + at.Minute()
	aligned := at.Second() == 0 && at.Nanosecond() == 0 &&
		((minutes >= 9*60+35 && minutes <= 11*60+30 && (minutes-(9*60+35))%5 == 0) ||
			(minutes >= 13*60+5 && minutes <= 15*60 && (minutes-(13*60+5))%5 == 0))
	if !aligned {
		writeError(response, http.StatusBadRequest, "invalid_dark_money_request", "at 必须是已完成的五分钟时点")
		return
	}
	if tradeDate == now.Format("2006-01-02") && at.After(now) {
		writeError(response, http.StatusBadRequest, "invalid_dark_money_request", "at 不能晚于当前时刻")
		return
	}
	if server.limitUpDarkMoney == nil {
		writeError(response, http.StatusServiceUnavailable, "dark_money_unavailable", "暗盘资金数据源暂不可用")
		return
	}
	result, err := server.limitUpDarkMoney.ReadLiveDarkMoney(request.Context(), tradeDate, []string{code}, at)
	if err != nil {
		server.logger.Warn("read user-requested dark money", "code", code, "trade_date", tradeDate, "error", err)
		writeJSON(response, http.StatusOK, envelope{
			Data: todayDarkMoneyData{Code: code},
			Meta: todayDarkMoneyMeta{
				StockCode: code, TradeDate: tradeDate, At: &at,
				Status: "failed", LogicalReads: 1,
				Error: "暗盘资金本次读取失败；排名结果不受影响",
			},
		})
		return
	}
	value, available := result[code]
	status := "unavailable"
	if available && value.Available && !value.SnapshotAt.IsZero() {
		status = "ready"
	} else {
		value = limitup.LiveDarkMoney{Code: code}
	}
	writeJSON(response, http.StatusOK, envelope{
		Data: darkMoneyData(value),
		Meta: todayDarkMoneyMeta{
			StockCode: code, TradeDate: tradeDate, At: &at,
			Status: status, LogicalReads: 1,
		},
	})
}

func latestCompletedDarkMoneyBucket(now time.Time) time.Time {
	local := now.In(limitup.Shanghai())
	minutes := local.Hour()*60 + local.Minute()
	switch {
	case minutes < 9*60+35:
		return time.Time{}
	case minutes <= 11*60+30:
		return time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), 0, 0, local.Location()).
			Truncate(5 * time.Minute)
	case minutes < 13*60+5:
		return time.Date(local.Year(), local.Month(), local.Day(), 11, 30, 0, 0, local.Location())
	case minutes <= 15*60:
		return time.Date(local.Year(), local.Month(), local.Day(), local.Hour(), local.Minute(), 0, 0, local.Location()).
			Truncate(5 * time.Minute)
	default:
		return time.Date(local.Year(), local.Month(), local.Day(), 15, 0, 0, 0, local.Location())
	}
}
