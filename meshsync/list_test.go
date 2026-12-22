package meshsync

import (
	"context"
	"errors"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

var listTestGVR = schema.GroupVersionResource{
	Group: "meshsync.test", Version: "v1", Resource: "widgets",
}

func newListTestClient() *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{listTestGVR: "WidgetList"},
	)
}

type listOptionsCapturingClient struct {
	dynamic.Interface
	options []metav1.ListOptions
}

func (client *listOptionsCapturingClient) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return &listOptionsCapturingResource{
		NamespaceableResourceInterface: client.Interface.Resource(gvr),
		client:                         client,
	}
}

type listOptionsCapturingResource struct {
	dynamic.NamespaceableResourceInterface
	client *listOptionsCapturingClient
}

func (resource *listOptionsCapturingResource) List(
	ctx context.Context,
	options metav1.ListOptions,
) (*unstructured.UnstructuredList, error) {
	resource.client.options = append(resource.client.options, options)
	return resource.NamespaceableResourceInterface.List(ctx, options)
}

func newListTestObject(name string) unstructured.Unstructured {
	object := unstructured.Unstructured{}
	object.SetGroupVersionKind(schema.GroupVersionKind{
		Group: listTestGVR.Group, Version: listTestGVR.Version, Kind: "Widget",
	})
	object.SetName(name)
	return object
}

func newListTestPage(continueToken string, names ...string) *unstructured.UnstructuredList {
	page := &unstructured.UnstructuredList{}
	for _, name := range names {
		page.Items = append(page.Items, newListTestObject(name))
	}
	page.SetContinue(continueToken)
	return page
}

func objectNames(objects []*unstructured.Unstructured) []string {
	names := make([]string, len(objects))
	for i, object := range objects {
		names[i] = object.GetName()
	}
	return names
}

func TestListAllObjectsSinglePage(t *testing.T) {
	fakeClient := newListTestClient()
	fakeClient.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, newListTestPage("", "first", "second"), nil
	})
	client := &listOptionsCapturingClient{Interface: fakeClient}

	objects, err := listAllObjects(context.Background(), client, listTestGVR)
	if err != nil {
		t.Fatalf("listAllObjects returned error: %v", err)
	}
	if got, want := objectNames(objects), []string{"first", "second"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("object names = %v, want %v", got, want)
	}
	if len(client.options) != 1 {
		t.Fatalf("LIST calls = %d, want 1", len(client.options))
	}
	if client.options[0].Limit != objectListPageLimit {
		t.Errorf("list limit = %d, want %d", client.options[0].Limit, objectListPageLimit)
	}
	if client.options[0].Continue != "" {
		t.Errorf("initial continuation token = %q, want empty", client.options[0].Continue)
	}
}

func TestListAllObjectsMultiplePages(t *testing.T) {
	fakeClient := newListTestClient()
	wantTokens := []string{"", "opaque/+token=="}
	page := 0
	fakeClient.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		switch page {
		case 0:
			page++
			return true, newListTestPage("opaque/+token==", "first"), nil
		case 1:
			page++
			return true, newListTestPage("", "second"), nil
		default:
			t.Fatal("unexpected extra LIST request")
			return true, nil, nil
		}
	})
	client := &listOptionsCapturingClient{Interface: fakeClient}

	objects, err := listAllObjects(context.Background(), client, listTestGVR)
	if err != nil {
		t.Fatalf("listAllObjects returned error: %v", err)
	}
	if got, want := objectNames(objects), []string{"first", "second"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("object names = %v, want %v", got, want)
	}
	if len(client.options) != len(wantTokens) {
		t.Fatalf("LIST calls = %d, want %d", len(client.options), len(wantTokens))
	}
	var gotTokens []string
	for _, options := range client.options {
		if options.Limit != objectListPageLimit {
			t.Errorf("list limit = %d, want %d", options.Limit, objectListPageLimit)
		}
		gotTokens = append(gotTokens, options.Continue)
	}
	if !reflect.DeepEqual(gotTokens, wantTokens) {
		t.Fatalf("continuation tokens = %q, want %q", gotTokens, wantTokens)
	}
}

func TestListAllObjectsFirstPageFailure(t *testing.T) {
	client := newListTestClient()
	client.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("first page failed")
	})

	objects, err := listAllObjects(context.Background(), client, listTestGVR)
	if err == nil {
		t.Fatal("listAllObjects returned no error")
	}
	if objects != nil {
		t.Fatalf("partial objects = %v, want nil", objectNames(objects))
	}
}

func TestListAllObjectsLaterPageFailureDiscardsPartialResults(t *testing.T) {
	fakeClient := newListTestClient()
	page := 0
	fakeClient.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		switch page {
		case 0:
			page++
			return true, newListTestPage("next", "partial"), nil
		case 1:
			return true, nil, errors.New("later page failed")
		default:
			t.Fatal("unexpected extra LIST request")
			return true, nil, nil
		}
	})
	client := &listOptionsCapturingClient{Interface: fakeClient}

	objects, err := listAllObjects(context.Background(), client, listTestGVR)
	if err == nil {
		t.Fatal("listAllObjects returned no error")
	}
	if objects != nil {
		t.Fatalf("partial objects = %v, want nil", objectNames(objects))
	}
}

func TestListAllObjectsContextCancellationDiscardsPartialResults(t *testing.T) {
	client := newListTestClient()
	ctx, cancel := context.WithCancel(context.Background())
	client.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		cancel()
		return true, newListTestPage("next", "partial"), nil
	})

	objects, err := listAllObjects(ctx, client, listTestGVR)
	if err == nil {
		t.Fatal("listAllObjects returned no error")
	}
	if objects != nil {
		t.Fatalf("partial objects = %v, want nil", objectNames(objects))
	}
}

func TestListAllObjectsRepeatedContinuationTokenDiscardsPartialResults(t *testing.T) {
	client := newListTestClient()
	client.PrependReactor("list", "widgets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, newListTestPage("same-token", "partial"), nil
	})

	objects, err := listAllObjects(context.Background(), client, listTestGVR)
	if err == nil {
		t.Fatal("listAllObjects returned no error")
	}
	if objects != nil {
		t.Fatalf("partial objects = %v, want nil", objectNames(objects))
	}
}
