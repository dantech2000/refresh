package health

import (
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
)

func TestInterleavedMetricPages(t *testing.T) {
	pages := []cwtypes.MetricDataResult{
		{Id: aws.String("cpu0"), Values: []float64{100, 80}},
		{Id: aws.String("cpu1"), Values: []float64{20}},
		{Id: aws.String("cpu0"), Values: []float64{0}},
	}
	series := mergeMetricPages(pages)
	if len(series) != 2 || !slices.Equal(series[0].Values, []float64{100, 80, 0}) {
		t.Fatalf("series %+v", series)
	}
	if cpu := meanCPU([]string{"a", "b"}, series); cpu["a"] != 60 || cpu["b"] != 20 {
		t.Fatal(cpu)
	}
}
func TestLargeScaleCannotWrapBelowQuota(t *testing.T) {
	l := launch{likely: 1 << 30, most: 1 << 30, vcpus: 4, types: []string{"m5.xlarge"}, scale: true}
	if outcome, _ := evaluateLaunches(0, 100, launches{list: []launch{l}}); outcome != Fail {
		t.Fatal(outcome)
	}
}
