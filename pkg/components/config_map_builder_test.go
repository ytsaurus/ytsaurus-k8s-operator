package components

import (
	_ "embed"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/apiproxy"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/canonize"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
)

//go:embed testdata/TestConfigMerge/http_proxy_config_wo_override.yson
var hpConfigWithoutOverride string

//go:embed testdata/TestConfigMerge/http_proxy_config_override.yson
var hpConfigOverride string

func TestConfigMerge(t *testing.T) {
	merged, err := overrideYsonConfigs(
		[]byte(hpConfigWithoutOverride),
		[]byte(hpConfigOverride),
		ConfigFormatYson,
	)
	require.NoError(t, err)
	canonize.Assert(t, merged)
}

func TestConfigMergePreservesFieldOrder(t *testing.T) {
	merged, err := overrideYsonConfigs(
		[]byte(`{
			root_first = 1;
			nested = { nested_first = 1; nested_last = 2; };
			list = [{ list_first = 1; list_last = 2; }];
			root_last = 2;
		}`),
		[]byte(`{
			nested = { nested_first = 3; nested_new = 4; };
			root_new = 3;
		}`),
		ConfigFormatYson,
	)
	require.NoError(t, err)

	result := string(merged)
	require.Less(t, strings.Index(result, "root_first"), strings.Index(result, "nested="))
	require.Less(t, strings.Index(result, "nested="), strings.Index(result, "list="))
	require.Less(t, strings.Index(result, "list="), strings.Index(result, "root_last"))
	require.Less(t, strings.Index(result, "root_last"), strings.Index(result, "root_new"))
	require.Less(t, strings.Index(result, "nested_first"), strings.Index(result, "nested_last"))
	require.Less(t, strings.Index(result, "nested_last"), strings.Index(result, "nested_new"))
	require.Less(t, strings.Index(result, "list_first"), strings.Index(result, "list_last"))
	require.Contains(t, result, `"nested_first"=3`)
}

func TestConfigYAMLTypes(t *testing.T) {
	merged, err := overrideYsonConfigs(
		[]byte(`{}`),
		[]byte(`{bool: true, number: 1, float: 0.5, string: str}`),
		ConfigFormatYaml,
	)
	require.NoError(t, err)
	canonize.Assert(t, merged)
}

func TestTextConfigOverrides(t *testing.T) {
	for _, format := range []ConfigFormat{ConfigFormatText, ConfigFormatProtoText} {
		t.Run(string(format), func(t *testing.T) {
			const filename = "sample.conf"
			const base = "generated config\n"
			for _, test := range []struct {
				name string
				data func(string) map[string]string
				want string
			}{
				{"unrelated override", func(string) map[string]string {
					return map[string]string{"other.conf": "unrelated"}
				}, base},
				{"full replacement", func(string) map[string]string {
					return map[string]string{filename: "replacement config\n"}
				}, "replacement config\n"},
				{"scoped replacement wins", func(name string) map[string]string {
					return map[string]string{filename: "general", name + "--" + filename: "scoped"}
				}, "scoped"},
				{"empty replacement", func(string) map[string]string {
					return map[string]string{filename: ""}
				}, ""},
				{"headers and footers", func(name string) map[string]string {
					return map[string]string{
						"header-" + filename: "general header\n", "footer-" + filename: "general footer\n",
						name + "--header-" + filename: "scoped header\n", name + "--footer-" + filename: "scoped footer\n",
					}
				}, "scoped header\ngeneral header\n" + base + "general footer\nscoped footer\n"},
				{"replacement then headers and footers", func(name string) map[string]string {
					return map[string]string{
						filename: "general", name + "--" + filename: "scoped\n",
						"header-" + filename: "header\n", "footer-" + filename: "footer\n",
					}
				}, "header\nscoped\nfooter\n"},
				{"replacement aliases", func(name string) map[string]string {
					return map[string]string{
						"all.yaml": "global", "all.yson": "global yson", "sample.yaml": "named",
						filename: "file", name + "--sample.yaml": "scoped alias",
					}
				}, "scoped alias"},
			} {
				t.Run(test.name, func(t *testing.T) {
					proxy := apiproxy.NewAPIProxy(&ytv1.Ytsaurus{}, nil, record.NewFakeRecorder(10), nil)
					builder := NewConfigMapBuilder(nil, proxy, "test-config", nil)
					builder.overridesMap = corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{ResourceVersion: "1"}, Data: test.data(builder.GetConfigMapName()),
					}
					got, err := builder.getConfig(ConfigGenerator{
						FileName: filename, ConfigOverridesName: "sample", GlobalOverridesName: "all", Format: format,
						Generator: func() ([]byte, error) { return []byte(base), nil },
					})
					require.NoError(t, err)
					require.Equal(t, test.want, string(got))
				})
			}
		})
	}
}
