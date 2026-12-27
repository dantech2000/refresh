package cmdutil

import (
	"context"
	"strings"
	"sync"

	"github.com/dantech2000/refresh/internal/awsx"
)

// NewAWS returns the function for Factory.AWS of a real run. The first call
// loads the AWS configuration from the global flags of f, the environment,
// and the active refresh context, resolves the credentials, and builds the
// provider. Later calls return the same provider. A failed call is not kept:
// the next call tries again.
//
// Loading runs under the --timeout budget even when ctx has a later deadline
// or none, so a credential source that stalls cannot hang a command that
// waits for hours.
func NewAWS(f *Factory) func(ctx context.Context) (*awsx.Provider, error) {
	// Pin selection on first use, including target resolution before AWS.
	var mu sync.Mutex
	var pinned *contextSelection
	f.active = func() (contextSelection, error) {
		mu.Lock()
		defer mu.Unlock()
		if pinned != nil {
			return *pinned, nil
		}
		name, value, ok, err := readActive(f)
		if err != nil {
			return contextSelection{}, err
		}
		pinned = &contextSelection{name, value, ok}
		return *pinned, nil
	}
	var provider *awsx.Provider
	slot := make(chan struct{}, 1)
	return func(ctx context.Context) (*awsx.Provider, error) {
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if provider != nil {
			return provider, nil
		}
		opts, err := awsOptions(f)
		if err != nil {
			return nil, err
		}
		if f.Global.Timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, f.Global.Timeout)
			defer cancel()
		}
		cfg, err := awsx.Load(ctx, opts)
		if err != nil {
			return nil, err
		}
		provider = awsx.NewProvider(cfg, func(o *awsx.ProviderOptions) {
			o.Timings = f.Timings
			o.MaxInFlight = f.Global.MaxConcurrency
		})
		return provider, nil
	}
}

// ProfileInEffect returns the AWS profile that the run uses, by the rules
// of NewAWS: --profile, else the profile of the active context, else
// AWS_PROFILE, else AWS_DEFAULT_PROFILE, else "". It is for display, such
// as the top bar of the UI.
func ProfileInEffect(f *Factory) (string, error) {
	opts, err := awsOptions(f)
	if err != nil {
		return "", err
	}
	profile, _, err := opts.EffectiveProfile()
	return profile, err
}

// ExplicitProfile returns the AWS profile that refresh gives the SDK:
// --profile, else the profile of the active context. A profile from
// AWS_PROFILE or AWS_DEFAULT_PROFILE is left out, because another tool
// that the run names reads the environment by itself. It is "" when the
// options cannot be read; the run reports that error itself.
func ExplicitProfile(f *Factory) string {
	opts, err := awsOptions(f)
	if err != nil {
		return ""
	}
	profile, explicit, err := opts.EffectiveProfile()
	if err != nil || !explicit {
		return ""
	}
	return profile
}

// awsOptions collects what decides the AWS profile and region of the run.
// It reads the context store also when the flags set both: a REFRESH_CONTEXT
// with a typing error, or a store that cannot be read, fails every command
// in the same way.
func awsOptions(f *Factory) (awsx.Options, error) {
	opts := awsx.Options{Profile: f.Global.Profile, MaxConcurrency: f.Global.MaxConcurrency}
	// With several --region values the first one is the home region. A
	// sweep reads the whole list.
	for _, r := range f.Global.Regions {
		if r = strings.TrimSpace(r); r != "" {
			opts.Region = r
			break
		}
	}

	name, active, ok, err := ActiveContext(f)
	if err != nil {
		return awsx.Options{}, err
	}
	if ok {
		opts.Context = &awsx.Context{Name: name, Profile: active.Profile, Region: active.Region}
	}
	return opts, nil
}
