package apiproxy

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ytv1 "github.com/ytsaurus/ytsaurus-k8s-operator/api/v1"
	"github.com/ytsaurus/ytsaurus-k8s-operator/pkg/consts"
)

func TestSyncObjectObservedGeneration(t *testing.T) {
	for _, test := range []struct {
		name        string
		annotations map[string]string
		want        string
	}{
		{name: "absent annotations", want: "3"},
		{name: "absent generation", annotations: map[string]string{"test": "value"}, want: "3"},
		{name: "explicitly empty generation", annotations: map[string]string{consts.ObservedGenerationAnnotationName: ""}},
		{name: "explicit generation", annotations: map[string]string{consts.ObservedGenerationAnnotationName: "1"}, want: "1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, ytv1.AddToScheme(scheme))
			k8s := fake.NewClientBuilder().WithScheme(scheme).Build()
			owner := &ytv1.Ytsaurus{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "test", UID: "owner", Generation: 3}}
			proxy := NewAPIProxy(owner, k8s, record.NewFakeRecorder(10), scheme)
			object := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "test", Annotations: test.annotations}}
			require.NoError(t, proxy.SyncObject(context.Background(), &corev1.ConfigMap{}, object))
			var actual corev1.ConfigMap
			require.NoError(t, k8s.Get(context.Background(), client.ObjectKeyFromObject(object), &actual))
			require.Equal(t, test.want, actual.Annotations[consts.ObservedGenerationAnnotationName])
			require.Contains(t, actual.Annotations, consts.ObservedGenerationAnnotationName)
		})
	}
}
