package admin

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpdateGroupRequestLimitFieldsTriState(t *testing.T) {
	t.Run("omitted means unchanged", func(t *testing.T) {
		var req UpdateGroupRequest
		require.NoError(t, json.Unmarshal([]byte(`{}`), &req))
		require.Nil(t, req.DailyLimitCNY.ToServiceInput())
		require.Nil(t, req.WeeklyLimitCNY.ToServiceInput())
		require.Nil(t, req.MonthlyLimitCNY.ToServiceInput())
	})

	t.Run("null means unlimited", func(t *testing.T) {
		var req UpdateGroupRequest
		require.NoError(t, json.Unmarshal([]byte(`{"daily_limit_cny":null}`), &req))
		limit := req.DailyLimitCNY.ToServiceInput()
		require.NotNil(t, limit)
		require.Negative(t, *limit)
	})

	t.Run("number is preserved", func(t *testing.T) {
		var req UpdateGroupRequest
		require.NoError(t, json.Unmarshal([]byte(`{"weekly_limit_cny":0,"monthly_limit_cny":42.5}`), &req))
		require.Equal(t, 0.0, *req.WeeklyLimitCNY.ToServiceInput())
		require.Equal(t, 42.5, *req.MonthlyLimitCNY.ToServiceInput())
	})
}
