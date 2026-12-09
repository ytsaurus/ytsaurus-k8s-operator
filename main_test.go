package main

import (
	"flag"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

func TestKubeAPIRateLimitOptions(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		qps       float32
		burst     int
		wantQPS   float32
		wantBurst int
	}{
		{name: "omitted flags", qps: -1, wantQPS: -1},
		{name: "preserve existing settings", qps: 20, burst: 30, wantQPS: 20, wantBurst: 30},
		{name: "QPS only", args: []string{"--kube-api-qps=12.5"}, qps: -1, burst: 30, wantQPS: 12.5, wantBurst: 30},
		{name: "burst only", args: []string{"--kube-api-burst=100"}, qps: 20, burst: 30, wantQPS: 20, wantBurst: 100},
		{name: "both flags", args: []string{"--kube-api-qps=50", "--kube-api-burst=100"}, qps: -1, wantQPS: 50, wantBurst: 100},
		{name: "client defaults", args: []string{"--kube-api-qps=0", "--kube-api-burst=0"}, qps: -1, burst: 30},
		{name: "disable throttling", args: []string{"--kube-api-qps=-1"}, qps: 20, burst: 30, wantQPS: -1, wantBurst: 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var options kubeAPIRateLimitOptions
			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			flags.SetOutput(io.Discard)
			options.bindFlags(flags)
			require.NoError(t, flags.Parse(tt.args))

			config := &rest.Config{QPS: tt.qps, Burst: tt.burst}
			options.apply(config)
			require.InDelta(t, tt.wantQPS, config.QPS, 0)
			require.Equal(t, tt.wantBurst, config.Burst)
		})
	}
}

func TestKubeAPIRateLimitInvalidFlags(t *testing.T) {
	for _, arg := range []string{
		"--kube-api-qps=-2",
		"--kube-api-qps=-0.5",
		"--kube-api-qps=NaN",
		"--kube-api-qps=Inf",
		"--kube-api-qps=1e40",
		"--kube-api-qps=invalid",
		"--kube-api-burst=-1",
		"--kube-api-burst=1.5",
		"--kube-api-burst=invalid",
	} {
		t.Run(arg, func(t *testing.T) {
			var options kubeAPIRateLimitOptions
			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			flags.SetOutput(io.Discard)
			options.bindFlags(flags)
			require.Error(t, flags.Parse([]string{arg}))
		})
	}
}
