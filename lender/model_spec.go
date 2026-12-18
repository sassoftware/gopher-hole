package lender

import (
	"fmt"
	"time"

	"github.com/sassoftware/gopher-hole/metrics"
)

// Feature declares one input of a model: where its value comes from and how it
// is normalized. A feature's position in ModelSpec.Features is its input index.
//
// Build features with LatestOf, TrendOf or DerivedOf and refine them with the
// chainable methods.
type Feature struct {
	// desc is the descriptor template. Descriptors fills in what only the spec
	// knows: the instance-specific metric name, default window and InputIndex.
	desc FeatureDescriptor
	// perInstance and min/max are spec-time concerns the runtime descriptor does
	// not carry (min/max end up in a FeatureNormalization).
	perInstance bool
	min, max    float64
}

// LatestOf is a feature fed by the most recent value of the named metric.
func LatestOf(metric string) Feature {
	return Feature{desc: FeatureDescriptor{SourceMetricName: metric}}
}

// TrendOf is a feature fed by the trend (slope per second) of the named metric.
func TrendOf(metric string) Feature {
	return Feature{desc: FeatureDescriptor{SourceMetricName: metric, UseTrend: true}}
}

// DerivedOf is a feature computed from the raw values of the features before it
// in the spec (see FeatureDescriptor.Derive).
func DerivedOf(fn func(inputs []float64) float64) Feature {
	return Feature{desc: FeatureDescriptor{Derive: fn}}
}

// PerInstance marks the metric name as a suffix: the metric read is
// "<instance><metric>", where instance is passed to ModelSpec.New. Without it
// the metric name is used as given, so one metric can be shared by every
// instance.
func (f Feature) PerInstance() Feature { f.perInstance = true; return f }

// Window sets how far back the feature looks, overriding ModelSpec.Window.
func (f Feature) Window(d time.Duration) Feature { f.desc.Window = d; return f }

// Normalize declares that the feature is scaled into the range implied by t
// using [min, max] (ignored for z-score, which needs the mean and deviation
// from trained weights). It only records the declaration: ModelSpec.Normalize
// scales training samples, Export stores it in the weights, and New applies it
// at inference for any feature whose Weights carry no normalization. A
// normalization stored in the Weights takes precedence.
func (f Feature) Normalize(t NormalizationType, min, max float64) Feature {
	f.desc.NormType, f.min, f.max = t, min, max
	return f
}

// ModelSpec declares a neural-network model once so that creating it,
// training it and running it cannot drift apart.
//
// To use it, list the Features, then either:
//   - set Weights (previously exported, typically embedded) and call New; or
//   - set Hidden, call Trainer for an untrained network, Train it, then
//     Export it and use the returned bytes as Weights.
type ModelSpec struct {
	// Features in input order.
	Features []Feature
	// Window is the default lookback for every feature. Zero means DefaultFeatureWindow.
	Window time.Duration
	// Weights is a network exported with ShallowNeuralNetwork.Export. The
	// architecture is read from it, and it must have one input per feature.
	Weights []byte
	// Hidden is the hidden-layer size of the untrained network returned by
	// Trainer. It is not used by New, which reads the size from Weights.
	Hidden int
}

func (s *ModelSpec) validate() error {
	if len(s.Features) == 0 {
		return fmt.Errorf("model spec has no features")
	}
	return nil
}

func (s *ModelSpec) metricName(f Feature, instance string) string {
	if f.perInstance {
		return instance + f.desc.SourceMetricName
	}
	return f.desc.SourceMetricName
}

// Descriptors returns the feature descriptors for the given instance.
func (s *ModelSpec) Descriptors(instance string) []*FeatureDescriptor {
	out := make([]*FeatureDescriptor, len(s.Features))
	for i, f := range s.Features {
		fd := f.desc
		fd.SourceMetricName = s.metricName(f, instance)
		fd.InputIndex = i
		if fd.Window == 0 {
			fd.Window = s.Window
		}
		out[i] = &fd
	}
	return out
}

// Normalizations returns the normalizations declared on the features. See
// Normalize to apply them to a training sample.
func (s *ModelSpec) Normalizations() []*FeatureNormalization {
	var out []*FeatureNormalization
	for i, f := range s.Features {
		if f.desc.NormType != "" {
			out = append(out, &FeatureNormalization{FeatureIndex: i, Type: f.desc.NormType, Min: f.min, Max: f.max})
		}
	}
	return out
}

// Normalize returns a copy of a raw sample (one value per feature, in natural
// units) scaled by the declared normalizations, ready to use as a training
// input.
func (s *ModelSpec) Normalize(raw []float64) []float64 {
	out := make([]float64, len(raw))
	copy(out, raw)
	for _, fn := range s.Normalizations() {
		if fn.FeatureIndex < len(out) {
			out[fn.FeatureIndex] = ApplyNormalization(raw[fn.FeatureIndex], fn)
		}
	}
	return out
}

// Trainer returns an untrained network with the spec's architecture (Hidden),
// not tied to any metrics. Train it on samples already scaled with
// Normalize (Train does not normalize, and it evaluates its loss on the
// samples as given), then pass it to Export.
func (s *ModelSpec) Trainer() (*ShallowNeuralNetwork, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	if s.Hidden <= 0 {
		return nil, fmt.Errorf("model spec needs a positive Hidden size to train")
	}
	return NewShallowNeuralNetwork(len(s.Features), s.Hidden, nil), nil
}

// Export attaches the spec's normalizations to a trained network and returns
// the bytes to use as Weights. Call it after training, so that inference
// scales raw metric values the same way the training samples were scaled.
func (s *ModelSpec) Export(trained *ShallowNeuralNetwork) ([]byte, error) {
	if err := trained.SetFeatureNormalizations(s.Normalizations()); err != nil {
		return nil, err
	}
	return trained.Export(), nil
}

// applyDeclaredNormalizations gives nn the declared min-max normalizations for
// features whose Weights carry none, so inference scales inputs even when the
// weights were not exported with Export. Normalizations stored in the weights
// win, and z-score is skipped because it needs statistics only trained weights have.
func (s *ModelSpec) applyDeclaredNormalizations(nn *ShallowNeuralNetwork) {
	stored := map[int]bool{}
	for _, fn := range nn.featureNormalizations {
		stored[fn.FeatureIndex] = true
	}
	for _, fn := range s.Normalizations() {
		if !stored[fn.FeatureIndex] && fn.Type != NormalizationZScore {
			nn.featureNormalizations = append(nn.featureNormalizations, fn)
		}
	}
}

// New creates the model for one instance (for example one lendee), looking up
// its metrics in mgr. The result satisfies AIModel and can be registered with a
// Lender directly.
func (s *ModelSpec) New(instance string, mgr *metrics.Manager) (*ShallowNeuralNetwork, error) {
	if mgr == nil {
		return nil, fmt.Errorf("metrics manager is nil")
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	if len(s.Weights) == 0 {
		return nil, fmt.Errorf("model spec has no Weights; train some with Trainer")
	}

	descriptors := s.Descriptors(instance)
	var used []*metrics.Metric
	seen := map[string]bool{}
	for _, fd := range descriptors {
		if fd.Derive != nil || seen[fd.SourceMetricName] {
			continue
		}
		m, err := mgr.GetMetric(fd.SourceMetricName)
		if err != nil {
			return nil, err
		}
		seen[fd.SourceMetricName] = true
		used = append(used, m)
	}

	nn := NewShallowNeuralNetwork(len(s.Features), 1, used)
	if err := nn.Import(s.Weights); err != nil {
		return nil, fmt.Errorf("import weights: %w", err)
	}
	if inputs, _, _ := nn.GetArchitecture(); inputs != len(s.Features) {
		return nil, fmt.Errorf("weights have %d inputs but the spec has %d features", inputs, len(s.Features))
	}
	if err := nn.SetFeatureDescriptors(descriptors); err != nil {
		return nil, err
	}
	s.applyDeclaredNormalizations(nn)
	return nn, nil
}
