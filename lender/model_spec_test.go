package lender

import (
	"testing"
	"time"

	"github.com/sassoftware/gopher-hole/metrics"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func specFixture(t *testing.T) (*ModelSpec, *metrics.Manager) {
	t.Helper()
	mgr := metrics.NewManager()
	for name, v := range map[string]float64{"cpu": 0.5, "a_depth": 40, "b_depth": 10, "a_out": 30} {
		m := metrics.NewMetric(name, nil)
		m.InsertRecord(v)
		require.NoError(t, mgr.Register(m))
	}
	return &ModelSpec{
		Hidden: 3,
		Features: []Feature{
			LatestOf("cpu"), // shared by every instance
			LatestOf("_depth").PerInstance().Normalize(NormalizationMinMax, 0, 100),
			LatestOf("_out").PerInstance(),
			DerivedOf(func(in []float64) float64 { return in[1] - in[2] }), // depth - out
		},
	}, mgr
}

// trainedSpec gives the fixture spec trained weights.
func trainedSpec(t *testing.T) (*ModelSpec, *metrics.Manager) {
	t.Helper()
	spec, mgr := specFixture(t)
	trainer, err := spec.Trainer()
	require.NoError(t, err)
	require.NoError(t, trainer.Train([]TrainingSample{
		{Inputs: []float64{0, 0, 0, 0}, Expected: []float64{0}},
		{Inputs: []float64{1, 1, 0, 1}, Expected: []float64{1}},
	}, 50, 0.5))
	spec.Weights, err = spec.Export(trainer)
	require.NoError(t, err)
	return spec, mgr
}

func TestModelSpec_New_ResolvesMetricsPerInstance(t *testing.T) {
	spec, mgr := trainedSpec(t)

	nn, err := spec.New("a", mgr)
	require.NoError(t, err)

	var names []string
	for _, m := range nn.ListMetrics() {
		names = append(names, m.GetName())
	}
	assert.Equal(t, []string{"cpu", "a_depth", "a_out"}, names) // derived feature reads no metric

	_, err = spec.New("b", mgr)
	require.Error(t, err) // b_out is not registered
	assert.Contains(t, err.Error(), "b_out")
}

func TestModelSpec_Predict_AppliesDerivedFeatureToRawValues(t *testing.T) {
	spec, mgr := trainedSpec(t)
	nn, err := spec.New("a", mgr)
	require.NoError(t, err)

	got, err := nn.Predict(nn.ListMetrics())
	require.NoError(t, err)
	// Derived input is the raw depth - out = 10; normalization applies only to the depth input.
	assert.InDelta(t, nn.PredictSample([]float64{0.5, 40, 30, 10})[0], got, 1e-9)
}

func TestModelSpec_TrainExportReload(t *testing.T) {
	spec, mgr := trainedSpec(t)

	// The trainer carries the spec's normalizations into the exported weights.
	loaded, err := spec.New("a", mgr)
	require.NoError(t, err)
	assert.Equal(t, spec.Normalizations(), loaded.featureNormalizations)

	// Each instance gets an independent model over its own metrics.
	out := metrics.NewMetric("b_out", nil)
	out.InsertRecord(1)
	require.NoError(t, mgr.Register(out))
	other, err := spec.New("b", mgr)
	require.NoError(t, err)
	assert.Equal(t, "b_depth", other.ListMetrics()[1].GetName())
}

func TestModelSpec_New_AppliesDeclaredNormalizationWhenWeightsHaveNone(t *testing.T) {
	spec, mgr := specFixture(t)
	trainer, err := spec.Trainer()
	require.NoError(t, err)
	spec.Weights = trainer.Export() // not spec.Export, so no normalizations are stored

	nn, err := spec.New("a", mgr)
	require.NoError(t, err)
	assert.Equal(t, spec.Normalizations(), nn.featureNormalizations)

	got, err := nn.Predict(nn.ListMetrics())
	require.NoError(t, err)
	assert.InDelta(t, nn.PredictSample([]float64{0.5, 40, 30, 10})[0], got, 1e-9)
	assert.InDelta(t, 0.4, nn.applyNormalizations([]float64{0.5, 40, 30, 10})[1], 1e-9)
}

func TestModelSpec_New_StoredNormalizationWins(t *testing.T) {
	spec, mgr := specFixture(t)
	trainer, err := spec.Trainer()
	require.NoError(t, err)
	stored := []*FeatureNormalization{{FeatureIndex: 1, Type: NormalizationMinMax, Min: 0, Max: 200}}
	require.NoError(t, trainer.SetFeatureNormalizations(stored))
	spec.Weights = trainer.Export()

	nn, err := spec.New("a", mgr)
	require.NoError(t, err)
	assert.Equal(t, stored, nn.featureNormalizations)
}

func TestModelSpec_New_Errors(t *testing.T) {
	spec, mgr := specFixture(t)

	_, err := (&ModelSpec{}).New("a", mgr)
	assert.ErrorContains(t, err, "no features")

	_, err = spec.New("a", mgr)
	assert.ErrorContains(t, err, "no Weights")

	_, err = (&ModelSpec{Features: spec.Features}).Trainer()
	assert.ErrorContains(t, err, "positive Hidden")

	other := NewShallowNeuralNetwork(2, 2, nil)
	spec.Weights = other.Export()
	_, err = spec.New("a", mgr)
	assert.ErrorContains(t, err, "2 inputs but the spec has 4 features")

	_, err = spec.New("a", nil)
	assert.ErrorContains(t, err, "manager is nil")
}

func TestModelSpec_Normalizations(t *testing.T) {
	spec, _ := specFixture(t)
	norms := spec.Normalizations()
	require.Len(t, norms, 1)
	assert.Equal(t, &FeatureNormalization{FeatureIndex: 1, Type: NormalizationMinMax, Min: 0, Max: 100}, norms[0])
}

func TestModelSpec_Normalize(t *testing.T) {
	spec, _ := specFixture(t)
	raw := []float64{0.5, 25, 30, 7}

	got := spec.Normalize(raw)

	assert.Equal(t, []float64{0.5, 0.25, 30, 7}, got) // only the depth feature declares a range
	assert.Equal(t, []float64{0.5, 25, 30, 7}, raw)   // input is not modified
}

func TestModelSpec_Descriptors_WindowAndIndex(t *testing.T) {
	spec := &ModelSpec{
		Window: time.Minute,
		Features: []Feature{
			LatestOf("a"),
			TrendOf("b").Window(time.Second),
			DerivedOf(func([]float64) float64 { return 0 }),
		},
	}

	ds := spec.Descriptors("x")

	require.Len(t, ds, 3)
	assert.Equal(t, time.Minute, ds[0].Window, "spec window is the default")
	assert.Equal(t, time.Second, ds[1].Window, "feature window overrides it")
	assert.True(t, ds[1].UseTrend)
	assert.NotNil(t, ds[2].Derive)
	for i, d := range ds {
		assert.Equal(t, i, d.InputIndex)
	}
}

func TestModelSpec_New_FeatureWindowIsApplied(t *testing.T) {
	spec, mgr := trainedSpec(t)
	spec.Features[0] = LatestOf("cpu").Window(time.Millisecond)
	nn, err := spec.New("a", mgr)
	require.NoError(t, err)

	time.Sleep(5 * time.Millisecond) // the cpu sample is now older than its window

	_, err = nn.Predict(nn.ListMetrics())
	assert.ErrorContains(t, err, `most recent value of metric "cpu"`)
}

func TestModelSpec_New_SharesOneMetricAcrossLatestAndTrend(t *testing.T) {
	mgr := metrics.NewManager()
	m := metrics.NewMetric("q", nil)
	m.InsertRecord(1)
	require.NoError(t, mgr.Register(m))
	spec := &ModelSpec{Hidden: 2, Features: []Feature{LatestOf("q"), TrendOf("q")}}
	trainer, err := spec.Trainer()
	require.NoError(t, err)
	spec.Weights, err = spec.Export(trainer)
	require.NoError(t, err)

	nn, err := spec.New("x", mgr)
	require.NoError(t, err)

	assert.Len(t, nn.ListMetrics(), 1)
}

func TestModelSpec_New_RejectsBadWeights(t *testing.T) {
	spec, mgr := specFixture(t)
	spec.Weights = []byte("not json")

	_, err := spec.New("a", mgr)

	assert.ErrorContains(t, err, "import weights")
}

func TestModelSpec_Derive_SeesEarlierDerivedValues(t *testing.T) {
	mgr := metrics.NewManager()
	m := metrics.NewMetric("v", nil)
	m.InsertRecord(3)
	require.NoError(t, mgr.Register(m))
	spec := &ModelSpec{Hidden: 2, Features: []Feature{
		LatestOf("v"),
		DerivedOf(func(in []float64) float64 { return in[0] * 2 }),
		DerivedOf(func(in []float64) float64 { return in[1] + 1 }),
	}}
	trainer, err := spec.Trainer()
	require.NoError(t, err)
	spec.Weights, err = spec.Export(trainer)
	require.NoError(t, err)
	nn, err := spec.New("x", mgr)
	require.NoError(t, err)

	got, err := nn.Predict(nn.ListMetrics())

	require.NoError(t, err)
	assert.InDelta(t, nn.PredictSample([]float64{3, 6, 7})[0], got, 1e-9)
}
