package meshsync

import (
	"context"

	"k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const objectListPageLimit int64 = 500

func listAllObjects(
	ctx context.Context,
	client dynamic.Interface,
	gvr schema.GroupVersionResource,
) ([]*unstructured.Unstructured, error) {
	var objects []*unstructured.Unstructured
	continuationToken := ""
	seenContinuationTokens := make(map[string]struct{})

	for {
		if err := ctx.Err(); err != nil {
			return nil, ErrListObjects(err.Error())
		}

		page, err := client.Resource(gvr).List(ctx, v1.ListOptions{
			Limit:    objectListPageLimit,
			Continue: continuationToken,
		})
		if err := ctx.Err(); err != nil {
			return nil, ErrListObjects(err.Error())
		}
		if err != nil {
			return nil, ErrListObjects(err.Error())
		}
		if page == nil {
			return nil, ErrListObjects("Kubernetes API returned an empty list response")
		}

		for i := range page.Items {
			objects = append(objects, &page.Items[i])
		}

		continuationToken = page.GetContinue()
		if continuationToken == "" {
			return objects, nil
		}
		if _, exists := seenContinuationTokens[continuationToken]; exists {
			return nil, ErrListObjects("pagination returned a repeated continuation token")
		}
		seenContinuationTokens[continuationToken] = struct{}{}
	}
}
