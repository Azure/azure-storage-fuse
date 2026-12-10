// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
	"github.com/Azure/azure-storage-fuse/v2/common"
)

// tokenRefreshMargin is how long before its expiry a cached source token is replaced.
const tokenRefreshMargin = 5 * time.Minute

// sourceReader returns the source URL and authorization for one server-side read of the source. Each call returns
// credentials valid for that request, so a long replacement does not outlive them.
type sourceReader func(ctx context.Context) (url string, authorization *string, err error)

// replaceExisting replaces the existing dst with src, and returns the ETag of the source version it copied.
func (bb *BlockBlob) replaceExisting(ctx context.Context, src, dst *blockblob.Client) (*time.Time, string, *azcore.ETag, error) {
	srcProps, err := src.GetProperties(ctx, &blob.GetPropertiesOptions{CPKInfo: bb.blobCPKOpt})
	if err != nil {
		return nil, "", nil, fmt.Errorf("read source properties: %w", err)
	}
	if srcProps.ETag == nil {
		return nil, "", nil, errors.New("missing source ETag")
	}
	dstProps, err := dst.GetProperties(ctx, &blob.GetPropertiesOptions{CPKInfo: bb.blobCPKOpt})
	if err != nil {
		return nil, "", nil, fmt.Errorf("read destination properties: %w", err)
	}
	lmt, etag, err := bb.replaceBlob(ctx, src, dst, srcProps, dstProps)
	return lmt, etag, srcProps.ETag, err
}

func (bb *BlockBlob) replaceBlob(ctx context.Context, src, dst *blockblob.Client, srcProps, dstProps blob.GetPropertiesResponse) (*time.Time, string, error) {
	if dstProps.ETag == nil {
		return nil, "", errors.New("missing destination ETag")
	}
	destination := &blob.AccessConditions{
		ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfMatch: dstProps.ETag},
	}
	source := &blob.SourceModifiedAccessConditions{SourceIfMatch: srcProps.ETag}
	headers := blob.ParseHTTPHeaders(srcProps)

	blocks, err := src.GetBlockList(ctx, blockblob.BlockListTypeCommitted, nil)
	if err != nil {
		return nil, "", fmt.Errorf("read source block list: %w", err)
	}
	read, err := bb.sourceReader(src)
	if err != nil {
		return nil, "", err
	}
	var sourceKey *blob.SourceCPKInfo
	if bb.blobCPKOpt != nil {
		sourceKey = &blob.SourceCPKInfo{
			SourceEncryptionAlgorithm: bb.blobCPKOpt.EncryptionAlgorithm,
			SourceEncryptionKey:       bb.blobCPKOpt.EncryptionKey,
			SourceEncryptionKeySHA256: bb.blobCPKOpt.EncryptionKeySHA256,
		}
	}

	if len(blocks.CommittedBlocks) == 0 {
		sourceURL, authorization, err := read(ctx)
		if err != nil {
			return nil, "", err
		}
		// Put Blob From URL publishes in one request without introducing a block list.
		resp, err := dst.UploadBlobFromURL(ctx, sourceURL, &blockblob.UploadBlobFromURLOptions{
			CopySourceAuthorization:        authorization,
			SourceModifiedAccessConditions: source,
			SourceCustomerProvidedKey:      sourceKey,
			AccessConditions:               destination,
			Metadata:                       srcProps.Metadata,
			HTTPHeaders:                    &headers,
			Tier:                           bb.Config.defaultTier,
			CPKInfo:                        bb.blobCPKOpt,
		})
		if err != nil {
			return nil, "", fmt.Errorf("publish source without committed blocks: %w", err)
		}
		return resp.LastModified, sanitizeEtag(resp.ETag), nil
	}

	var length int64
	for _, block := range blocks.CommittedBlocks {
		if block == nil || block.Size == nil || *block.Size <= 0 || *block.Size > blockblob.MaxStageBlockBytes {
			return nil, "", errors.New("cannot stage source block without changing its layout")
		}
		length += *block.Size
	}
	if srcProps.ContentLength == nil || length != *srcProps.ContentLength {
		return nil, "", errors.New("source block list does not match the source length")
	}

	ids, err := newDestinationBlockIDs(ctx, dst, len(blocks.CommittedBlocks))
	if err != nil {
		return nil, "", err
	}

	stage := func(ctx context.Context, i int, offset int64) error {
		sourceURL, authorization, err := read(ctx)
		if err == nil {
			_, err = dst.StageBlockFromURL(ctx, ids[i], sourceURL, &blockblob.StageBlockFromURLOptions{
				CopySourceAuthorization:        authorization,
				SourceModifiedAccessConditions: source,
				SourceCustomerProvidedKey:      sourceKey,
				CPKInfo:                        bb.blobCPKOpt,
				Range:                          blob.HTTPRange{Offset: offset, Count: *blocks.CommittedBlocks[i].Size},
			})
		}
		if err != nil {
			return fmt.Errorf("stage source block at offset %d: %w", offset, err)
		}
		return nil
	}
	if err := bb.stageInParallel(ctx, blocks.CommittedBlocks, stage); err != nil {
		return nil, "", err
	}

	// The committed destination stays visible until this conditional publish succeeds.
	resp, err := dst.CommitBlockList(ctx, ids, &blockblob.CommitBlockListOptions{
		AccessConditions: destination,
		Metadata:         srcProps.Metadata,
		HTTPHeaders:      &headers,
		Tier:             bb.Config.defaultTier,
		CPKInfo:          bb.blobCPKOpt,
	})
	if err != nil {
		return nil, "", fmt.Errorf("publish staged replacement: %w", err)
	}
	return resp.LastModified, sanitizeEtag(resp.ETag), nil
}

// newDestinationBlockIDs returns count unused block IDs for dst. Azure requires the IDs of a blob's uncommitted blocks
// to have one length; committed IDs may differ, because the new block list replaces them.
func newDestinationBlockIDs(ctx context.Context, dst *blockblob.Client, count int) ([]string, error) {
	pending, err := dst.GetBlockList(ctx, blockblob.BlockListTypeUncommitted, nil)
	if err != nil {
		return nil, fmt.Errorf("read destination block list: %w", err)
	}
	length := int64(common.BlockIDLength)
	used := make(map[string]bool)
	for i, block := range pending.UncommittedBlocks {
		if block == nil || block.Name == nil {
			return nil, errors.New("missing destination block ID")
		}
		n := common.GetIdLength(*block.Name)
		if i == 0 {
			length = n
		}
		if n <= 0 || n > 64 || n != length {
			return nil, errors.New("destination has uncommitted blocks with unusable IDs")
		}
		used[*block.Name] = true
	}

	ids := make([]string, count)
	for i := range ids {
		for ids[i] == "" || used[ids[i]] {
			ids[i] = common.GetBlockID(length)
		}
		used[ids[i]] = true
	}
	return ids, nil
}

// stageInParallel calls stage for each block with its offset, at most max-concurrency at a time, and returns the first
// error. After an error it starts no further blocks.
func (bb *BlockBlob) stageInParallel(ctx context.Context, blocks []*blockblob.Block, stage func(context.Context, int, int64) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	slots := make(chan struct{}, max(1, int(bb.Config.maxConcurrency)))
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	var offset int64
	for i, block := range blocks {
		slots <- struct{}{}
		if ctx.Err() != nil {
			<-slots
			break
		}
		wg.Add(1)
		go func(i int, offset int64) {
			defer wg.Done()
			defer func() { <-slots }()
			if err := stage(ctx, i, offset); err != nil {
				once.Do(func() {
					firstErr = err
					cancel()
				})
			}
		}(i, offset)
		offset += *block.Size
	}
	wg.Wait()
	return firstErr
}

func (bb *BlockBlob) sourceReader(src *blockblob.Client) (sourceReader, error) {
	switch bb.Auth.(type) {
	case nil, *azAuthBlobSAS:
		return func(context.Context) (string, *string, error) { return src.URL(), nil, nil }, nil
	case *azAuthBlobKey:
		return func(context.Context) (string, *string, error) {
			// Signing is local, so each request gets a signature that is valid for its whole duration.
			url, err := src.GetSASURL(sas.BlobPermissions{Read: true}, time.Now().Add(time.Hour), nil)
			if err != nil {
				return "", nil, fmt.Errorf("authorize source URL with shared key: %w", err)
			}
			return url, nil, nil
		}, nil
	default:
		provider, ok := bb.Auth.(interface {
			getTokenCredential() (azcore.TokenCredential, error)
		})
		if !ok {
			return nil, errors.New("unsupported authentication for server-side replacement")
		}
		cred, err := provider.getTokenCredential()
		if err != nil {
			return nil, fmt.Errorf("create source copy credential: %w", err)
		}
		// Not every credential caches its tokens, so reuse a token until it is about to expire.
		var mu sync.Mutex
		var token azcore.AccessToken
		return func(ctx context.Context) (string, *string, error) {
			mu.Lock()
			defer mu.Unlock()
			if token.Token == "" || time.Until(token.ExpiresOn) < tokenRefreshMargin {
				t, err := cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{"https://storage.azure.com/.default"}})
				if err != nil {
					return "", nil, fmt.Errorf("authorize source URL with Microsoft Entra ID: %w", err)
				}
				token = t
			}
			authorization := "Bearer " + token.Token
			return src.URL(), &authorization, nil
		}, nil
	}
}
