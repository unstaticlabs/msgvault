package daemonclient

import (
	"context"
	"errors"

	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func (c *Client) SearchRetainedDocumentText(ctx context.Context, query generated.SearchDocumentsQuery) (generated.LegacyOCRSearchResponse, error) {
	response, err := APIResponse(c, func(client *apiclient.Client) (*generated.SearchDocumentsResp, error) {
		return client.SearchDocumentsWithResponse(ctx, &generated.SearchDocumentsRequestOptions{Query: &query})
	})
	if err != nil {
		return generated.LegacyOCRSearchResponse{}, err
	}
	if response.JSON200 == nil {
		return generated.LegacyOCRSearchResponse{}, errors.New("retained document search: empty response")
	}
	return *response.JSON200, nil
}
