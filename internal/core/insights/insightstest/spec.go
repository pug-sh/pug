// Package insightstest holds what tests of insights in several packages share.
package insightstest

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/pug-sh/pug/internal/gen/proto/common/v1"
	insightsv1 "github.com/pug-sh/pug/internal/gen/proto/shared/insights/v1"
)

// OverMaxSize is a trends spec that breaks no rule and is larger than 256 KiB:
// one event whose filter holds 300 values of 1,000 characters.
func OverMaxSize() *insightsv1.InsightQuerySpec {
	values := make([]string, 300)
	for i := range values {
		values[i] = strings.Repeat("v", 1000)
	}
	return insightsv1.InsightQuerySpec_builder{
		InsightType: insightsv1.InsightType_INSIGHT_TYPE_TRENDS.Enum(),
		Events: []*insightsv1.EventQuery{insightsv1.EventQuery_builder{
			Event: commonv1.EventFilter_builder{
				Kind: proto.String("view"),
				Filters: []*commonv1.PropertyFilter{commonv1.PropertyFilter_builder{
					Property: proto.String("plan"),
					Operator: commonv1.FilterOperator_FILTER_OPERATOR_IN.Enum(),
					Values:   values,
				}.Build()},
			}.Build(),
			Aggregation: insightsv1.AggregationType_AGGREGATION_TYPE_TOTAL.Enum(),
		}.Build()},
	}.Build()
}

// OfSize is OverMaxSize cut down to exactly n bytes, with two breakdowns, so that it can be a sunburst.
func OfSize(n int) *insightsv1.InsightQuerySpec {
	spec := OverMaxSize()
	spec.SetBreakdowns([]*insightsv1.Breakdown{
		insightsv1.Breakdown_builder{Property: proto.String("$country")}.Build(),
		insightsv1.Breakdown_builder{Property: proto.String("$city")}.Build(),
	})
	filter := spec.GetEvents()[0].GetEvent().GetFilters()[0]
	values, over := filter.GetValues(), proto.Size(spec)-n
	for i := range values {
		cut := over / len(values)
		if i < over%len(values) {
			cut++
		}
		values[i] = values[i][cut:]
	}
	filter.SetValues(values)
	return spec
}

// ErrOverMemory is what ClickHouse says of a query that needs more memory than it may use.
var ErrOverMemory error = &clickhouse.Exception{Code: 241, Message: "Query memory limit exceeded: would use 4.01 GiB, maximum: 4.00 GiB."}

// TooMuchMemory is what whoever asked for it is told, and PickerTooMuchMemory when that was a filter
// picker.
const (
	TooMuchMemory       = "This query needs too much memory. Pick a shorter time range or fewer breakdowns."
	PickerTooMuchMemory = "This query needs too much memory."
)

// OverMemory is a ClickHouse whose every query needs more memory than it may use.
type OverMemory struct{ driver.Conn }

func (OverMemory) Query(context.Context, string, ...any) (driver.Rows, error) {
	return nil, ErrOverMemory
}

// Empty is a ClickHouse without events: every query finds no rows.
type Empty struct{ driver.Conn }

func (Empty) Query(context.Context, string, ...any) (driver.Rows, error) {
	return NoRows{}, nil
}

// NoRows is what a query that finds nothing returns.
type NoRows struct{ driver.Rows }

func (NoRows) Next() bool   { return false }
func (NoRows) Err() error   { return nil }
func (NoRows) Close() error { return nil }

// NoRedis is a client of a Redis that isn't there, which costs an answer only its cache.
func NoRedis() *redis.Client {
	return redis.NewClient(&redis.Options{
		MaxRetries: -1, DialerRetries: 1,
		Dialer: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no Redis here") },
	})
}
