//go:build darwin || linux

package security

import (
	"runtime"

	"github.com/anaregdesign/lantern/server/internal/security/internal/nativetime"
)

// Only the private production composition calls this factory. The configured
// source must be supplied read-only by the deployment; missing configuration
// refuses. Containers do not inherit a host time service or source implicitly.
func newNativeAuthorityTimeOwner() (*authorityTimeOwner, error) {
	return newNativeAuthorityTimeOwnerFrom(newNativeAuthorityTimeProducer)
}

// Explicit private dependencies let tests exercise refusal without consulting
// host configuration or sending public traffic. Normal composition is fixed.
func newNativeAuthorityTimeOwnerFrom(factory func() (*authorityTimeProducer, error)) (*authorityTimeOwner, error) {
	producer, err := factory()
	if err != nil {
		return nil, err
	}
	if producer.source.host != "time.asia.apple.com" {
		producer.close()
		return nil, errAuthorityTime
	}
	return startAuthorityTimeOwner(producer), nil
}

func newNativeAuthorityTimeProducer() (*authorityTimeProducer, error) {
	return newNativeAuthorityTimeProducerFrom(nativetime.ReadFile, newNativeAuthorityTimeSampler)
}

func newNativeAuthorityTimeProducerFrom(read func(string, int64) ([]byte, error), sampler func() (func() (authorityTimeStamp, error), error)) (*authorityTimeProducer, error) {
	config, err := read("/etc/ntp.conf", 4096)
	if err != nil {
		return nil, err
	}
	source, err := parseAuthorityTimeSource(config)
	if err != nil {
		return nil, err
	}
	sample, err := sampler()
	if err != nil {
		return nil, err
	}
	return &authorityTimeProducer{source: source, sample: sample}, nil
}

func newNativeAuthorityTimeSampler() (func() (authorityTimeStamp, error), error) {
	if runtime.GOOS == "darwin" && runtime.GOARCH != "arm64" {
		return nil, errAuthorityTime
	}
	return adaptNativeAuthorityTimeSampler(nativetime.NewSampler())
}

func adaptNativeAuthorityTimeSampler(sample func() (nativetime.Sample, error), err error) (func() (authorityTimeStamp, error), error) {
	if err != nil {
		return nil, err
	}
	return func() (authorityTimeStamp, error) {
		stamp, err := sample()
		return authorityTimeStamp{boot: stamp.Boot, process: stamp.Process, nanos: stamp.Nanos}, err
	}, nil
}
