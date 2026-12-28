package handler

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/MirrorChyan/resource-backend/internal/pkg/errs"
)

func TestParseSummaryIDs(t *testing.T) {
	ids, err := parseSummaryIDs(" MAA, ,M9A,MAA,")
	require.NoError(t, err)
	require.Equal(t, []string{"MAA", "M9A"}, ids, "blanks and repeats are skipped")

	distinct := func(n int) string {
		ids := make([]string, n)
		for i := range ids {
			ids[i] = "r" + strconv.Itoa(i)
		}
		return strings.Join(ids, ",")
	}
	ids, err = parseSummaryIDs(distinct(maxSummaryResources) + ",r0")
	require.NoError(t, err)
	require.Len(t, ids, maxSummaryResources, "the bound counts distinct ids")

	for _, raw := range []string{"", " , ", distinct(maxSummaryResources + 1)} {
		_, err := parseSummaryIDs(raw)
		require.Equal(t, errs.ErrInvalidParams, err, "%.20q", raw)
	}
}
