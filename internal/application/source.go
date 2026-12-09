package application

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// pageSize is the number of objects one list call asks for.
const pageSize = 500

// DynamicSource reads the given resource types through a dynamic client.
func DynamicSource(dyn dynamic.Interface, resources []Resource) Source {
	return &dynamicSource{dyn: dyn, resources: resources}
}

type dynamicSource struct {
	dyn       dynamic.Interface
	resources []Resource
}

func (s *dynamicSource) Resources() []Resource { return s.resources }

func (s *dynamicSource) client(r Resource, namespace string) dynamic.ResourceInterface {
	if namespace == "" || !r.Namespaced {
		return s.dyn.Resource(r.GVR())
	}
	return s.dyn.Resource(r.GVR()).Namespace(namespace)
}

func (s *dynamicSource) Get(ctx context.Context, r Resource, namespace, name string) (*unstructured.Unstructured, error) {
	obj, err := s.client(r, namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return obj, err
}

func (s *dynamicSource) List(ctx context.Context, r Resource, namespace, selector string, visit func(*unstructured.Unstructured)) error {
	opts := metav1.ListOptions{Limit: pageSize, LabelSelector: selector}
	for {
		page, err := s.client(r, namespace).List(ctx, opts)
		if err != nil {
			return err
		}
		for i := range page.Items {
			visit(&page.Items[i])
		}
		if opts.Continue = page.GetContinue(); opts.Continue == "" {
			return nil
		}
	}
}
