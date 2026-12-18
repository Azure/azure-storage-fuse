// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"
	"github.com/vibhansa-msft/blobfilter"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/datalakeerror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/directory"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/file"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/filesystem"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/service"
)

type Datalake struct {
	AzStorageConnection
	Auth           azAuth
	Service        *service.Client
	Filesystem     *filesystem.Client
	BlockBlob      BlockBlob
	datalakeCPKOpt *file.CPKInfo
}

// Verify that Datalake implements AzConnection interface
var _ AzConnection = &Datalake{}

// transformAccountEndpoint
// Users must set an endpoint to allow blobfuse to
// 1. support Azure clouds (ex: Public, Zonal DNS, China, Germany, Gov, etc)
// 2. direct REST APIs to a truly custom endpoint (ex: www dot custom-domain dot com)
// We can handle case 1 by simply replacing the .dfs. to .blob. and blobfuse will work fine.
// However, case 2 will not work since the endpoint likely only redirects to the dfs endpoint and not the blob endpoint, so we don't know what endpoint to use when we call blob endpoints.
// This is also a known problem with the SDKs.
func transformAccountEndpoint(potentialDfsEndpoint string) string {
	if strings.Contains(potentialDfsEndpoint, ".dfs.") {
		return strings.ReplaceAll(potentialDfsEndpoint, ".dfs.", ".blob.")
	} else {
		// Should we just throw here?
		log.Warn("Datalake::transformAccountEndpoint : Detected use of a custom endpoint. Not all operations are guaranteed to work.")
	}
	return potentialDfsEndpoint
}

// transformConfig transforms the adls config to a blob config
func transformConfig(dlConfig AzStorageConfig) AzStorageConfig {
	bbConfig := dlConfig
	bbConfig.authConfig.AccountType = EAccountType.BLOCK()
	bbConfig.authConfig.Endpoint = transformAccountEndpoint(dlConfig.authConfig.Endpoint)
	bbConfig.isHNS = true
	return bbConfig
}

func (dl *Datalake) Configure(cfg AzStorageConfig) error {
	dl.Config = cfg

	if dl.Config.cpkEnabled {
		dl.datalakeCPKOpt = &file.CPKInfo{
			EncryptionKey:       &dl.Config.cpkEncryptionKey,
			EncryptionKeySHA256: &dl.Config.cpkEncryptionKeySha256,
			EncryptionAlgorithm: to.Ptr(directory.EncryptionAlgorithmTypeAES256),
		}
	}

	err := dl.BlockBlob.Configure(transformConfig(cfg))

	// List call shall always retrieved permissions for HNS accounts
	dl.BlockBlob.listDetails.Permissions = true

	return err
}

// For dynamic config update the config here
func (dl *Datalake) UpdateConfig(cfg AzStorageConfig) error {
	dl.Config.blockSize = cfg.blockSize
	dl.Config.maxConcurrency = cfg.maxConcurrency
	dl.Config.defaultTier = cfg.defaultTier
	dl.Config.ignoreAccessModifiers = cfg.ignoreAccessModifiers
	return dl.BlockBlob.UpdateConfig(cfg)
}

// UpdateServiceClient : Update the SAS specified by the user and create new service client
func (dl *Datalake) UpdateServiceClient(key, value string) (err error) {
	if key == "saskey" {
		dl.Auth.setOption(key, value)
		// get the service client with updated SAS
		svcClient, err := dl.Auth.getServiceClient(&dl.Config)
		if err != nil {
			log.Err("Datalake::UpdateServiceClient : Failed to get service client [%s]", err.Error())
			return err
		}

		// update the service client
		dl.Service = svcClient.(*service.Client)

		// Update the filesystem client
		dl.Filesystem = dl.Service.NewFileSystemClient(dl.Config.container)
	}
	return dl.BlockBlob.UpdateServiceClient(key, value)
}

// createServiceClient : Create the service client
func (dl *Datalake) createServiceClient() (*service.Client, error) {
	log.Trace("Datalake::createServiceClient : Getting service client")

	dl.Auth = getAzAuth(dl.Config.authConfig)
	if dl.Auth == nil {
		log.Err("Datalake::createServiceClient : Failed to retrieve auth object")
		return nil, fmt.Errorf("failed to retrieve auth object")
	}

	svcClient, err := dl.Auth.getServiceClient(&dl.Config)
	if err != nil {
		log.Err("Datalake::createServiceClient : Failed to get service client [%s]", err.Error())
		return nil, err
	}

	return svcClient.(*service.Client), nil
}

// SetupPipeline : Based on the config setup the ***URLs
func (dl *Datalake) SetupPipeline() error {
	log.Trace("Datalake::SetupPipeline : Setting up")
	var err error

	// create the service client
	dl.Service, err = dl.createServiceClient()
	if err != nil {
		log.Err("Datalake::SetupPipeline : Failed to get service client [%s]", err.Error())
		return err
	}

	// create the filesystem client
	dl.Filesystem = dl.Service.NewFileSystemClient(dl.Config.container)

	return dl.BlockBlob.SetupPipeline()
}

// TestPipeline : Validate the credentials specified in the auth config
func (dl *Datalake) TestPipeline() error {
	log.Trace("Datalake::TestPipeline : Validating")

	if dl.Config.mountAllContainers {
		return nil
	}

	if dl.Filesystem == nil || dl.Filesystem.DFSURL() == "" || dl.Filesystem.BlobURL() == "" {
		log.Err("Datalake::TestPipeline : Filesystem Client is not built, check your credentials")
		return errors.New("filesystem client is not built, check your credentials")
	}

	// The DFS and Blob validation probes use separate clients and have no result
	// dependency, so run them concurrently to reduce mount latency. The DFS-first
	// error precedence is preserved when evaluating the results below.
	var wg sync.WaitGroup
	var dfsErr, blobErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		dfsErr = dl.testDFSPipeline()
	}()
	go func() {
		defer wg.Done()
		blobErr = dl.BlockBlob.TestPipeline()
	}()
	wg.Wait()

	if dfsErr != nil {
		return dfsErr
	}
	return blobErr
}

// testDFSPipeline : Validate the credentials using the DFS endpoint
func (dl *Datalake) testDFSPipeline() error {
	maxResults := int32(2)
	listPathPager := dl.Filesystem.NewListPathsPager(false, &filesystem.ListPathsOptions{
		MaxResults: &maxResults,
		Prefix:     &dl.Config.prefixPath,
	})

	// we are just validating the auth mode used. So, no need to iterate over the pages
	resp, err := listPathPager.NextPage(context.Background())
	if err != nil {
		log.Err("Datalake::TestPipeline : Failed to validate account with given auth %s", err.Error())
		var respErr *azcore.ResponseError
		errors.As(err, &respErr)
		if respErr != nil {
			return fmt.Errorf("Datalake::TestPipeline : [%s]", respErr.ErrorCode)
		}
		return err
	} else {
		// If the account is not HNS, then the permissions will be nil
		// For empty containers there will be another check done by block_blob TestPipeline
		// so no need to error out if there are no paths
		if len(resp.Paths) > 0 {
			if resp.Paths[0].Permissions == nil {
				// This is to block FNS account being mounted as HNS account
				return fmt.Errorf("Datalake::TestPipeline : Account is not HNS, kindly set correct account type")
			}
		}
	}

	return nil
}

// IsAccountADLS : Check account is ADLS or not
func (dl *Datalake) IsAccountADLS() bool {
	return dl.BlockBlob.IsAccountADLS()
}

func (dl *Datalake) ListContainers() ([]string, error) {
	log.Trace("Datalake::ListContainers : Listing containers")
	return dl.BlockBlob.ListContainers()
}

func (dl *Datalake) SetPrefixPath(path string) error {
	log.Trace("Datalake::SetPrefixPath : path %s", path)
	dl.Config.prefixPath = path
	return dl.BlockBlob.SetPrefixPath(path)
}

// CreateFile : Create a new file in the filesystem/directory
func (dl *Datalake) CreateFile(name string, mode os.FileMode) error {
	log.Trace("Datalake::CreateFile : name %s", name)
	etag, err := dl.BlockBlob.createFileIfAbsent(name)
	if err != nil {
		log.Err("Datalake::CreateFile : Failed to create file %s [%s]", name, err.Error())
		return err
	}

	err = dl.changeMod(name, mode, etag)
	if err != nil {
		log.Err("Datalake::CreateFile : Failed to set permissions on file %s [%s]", name, err.Error())
		if cleanupErr := dl.BlockBlob.deleteFileIfMatch(name, etag); cleanupErr != nil {
			log.Err("Datalake::CreateFile : Failed to remove partially created file %s [%s]", name, cleanupErr.Error())
			return errors.Join(err, fmt.Errorf("failed to remove partially created file %s: %w", name, cleanupErr))
		}
		return err
	}

	return nil
}

// CreateDirectory : Create a new directory in the filesystem/directory
func (dl *Datalake) CreateDirectory(name string) error {
	log.Trace("Datalake::CreateDirectory : name %s", name)

	directoryURL := dl.Filesystem.NewDirectoryClient(filepath.Join(dl.Config.prefixPath, name))
	_, err := directoryURL.Create(context.Background(), &directory.CreateOptions{
		CPKInfo: dl.datalakeCPKOpt,
		AccessConditions: &directory.AccessConditions{
			ModifiedAccessConditions: &directory.ModifiedAccessConditions{
				IfNoneMatch: to.Ptr(azcore.ETagAny),
			},
		},
	})

	if err != nil {
		serr := storeDatalakeErrToErr(err)
		switch serr {
		case InvalidPermission:
			log.Err("Datalake::CreateDirectory : Insufficient permissions for %s [%s]", name, err.Error())
			return syscall.EACCES
		case ErrFileAlreadyExists:
			log.Err("Datalake::CreateDirectory : Path already exists for %s [%s]", name, err.Error())
			return syscall.EEXIST
		case ErrPathTooDeep:
			log.Err("Datalake::CreateDirectory : Path is too deep for %s [%s]", name, err.Error())
			return syscall.ENAMETOOLONG
		default:
			log.Err("Datalake::CreateDirectory : Failed to create directory %s [%s]", name, err.Error())
			return err
		}
	}

	return nil
}

// CreateLink : Create a symlink in the filesystem/directory
func (dl *Datalake) CreateLink(source string, target string) error {
	log.Trace("Datalake::CreateLink : %s -> %s", source, target)
	return dl.BlockBlob.CreateLink(source, target)
}

// DeleteFile : Delete a file in the filesystem/directory
func (dl *Datalake) DeleteFile(name string) (err error) {
	log.Trace("Datalake::DeleteFile : name %s", name)
	fileClient := dl.Filesystem.NewFileClient(filepath.Join(dl.Config.prefixPath, name))
	_, err = fileClient.Delete(context.Background(), nil)
	if err != nil {
		serr := storeDatalakeErrToErr(err)
		switch serr {
		case ErrFileNotFound:
			log.Err("Datalake::DeleteFile : %s does not exist", name)
			return syscall.ENOENT
		case BlobIsUnderLease:
			log.Err("Datalake::DeleteFile : %s is under lease [%s]", name, err.Error())
			return syscall.EIO
		case InvalidPermission:
			log.Err("Datalake::DeleteFile : Insufficient permissions for %s [%s]", name, err.Error())
			return syscall.EACCES
		default:
			log.Err("Datalake::DeleteFile : Failed to delete file %s [%s]", name, err.Error())
			return err
		}
	}

	return nil
}

// DeleteDirectory : Delete a directory in the filesystem/directory
func (dl *Datalake) DeleteDirectory(name string) (err error) {
	log.Trace("Datalake::DeleteDirectory : name %s", name)

	// The directory client of the SDK deletes a directory recursively. Delete the directory as a path instead, which is
	// not recursive, so that the service refuses to delete a directory that has children. The caller checks that the
	// directory is empty first, but a child can be created in between, or be missing from the cache the check used.
	pathClient := dl.Filesystem.NewFileClient(filepath.Join(dl.Config.prefixPath, name))
	_, err = pathClient.Delete(context.Background(), nil)
	if err != nil {
		switch storeDatalakeErrToErr(err) {
		case ErrDirectoryNotEmpty:
			log.Err("Datalake::DeleteDirectory : %s is not empty", name)
			return syscall.ENOTEMPTY
		case ErrFileNotFound:
			log.Err("Datalake::DeleteDirectory : %s does not exist", name)
			return syscall.ENOENT
		default:
			log.Err("Datalake::DeleteDirectory : Failed to delete directory %s [%s]", name, err.Error())
			return err
		}
	}

	return nil
}

// RenameFile : Rename the file
// While renaming the file, Creation time is preserved but LMT is changed for the destination blob.
// and also Etag of the destination blob changes
func (dl *Datalake) RenameFile(source string, target string, srcAttr *internal.ObjAttr) error {
	log.Trace("Datalake::RenameFile : %s -> %s", source, target)

	fileClient := dl.Filesystem.NewFileClient(filepath.Join(dl.Config.prefixPath, source))

	renameResponse, err := fileClient.Rename(context.Background(), filepath.Join(dl.Config.prefixPath, target), &file.RenameOptions{
		CPKInfo: dl.datalakeCPKOpt,
	})
	if err != nil {
		serr := storeDatalakeErrToErr(err)
		if serr == ErrFileNotFound {
			log.Err("Datalake::RenameFile : %s does not exist", source)
			return syscall.ENOENT
		} else {
			log.Err("Datalake::RenameFile : Failed to rename file %s to %s [%s]", source, target, err.Error())
			return err
		}
	}
	modifyLMTandEtag(srcAttr, renameResponse.LastModified, sanitizeEtag(renameResponse.ETag))
	return nil
}

// RenameDirectory : Rename the directory
func (dl *Datalake) RenameDirectory(source string, target string) error {
	log.Trace("Datalake::RenameDirectory : %s -> %s", source, target)

	directoryClient := dl.Filesystem.NewDirectoryClient(filepath.Join(dl.Config.prefixPath, source))
	_, err := directoryClient.Rename(context.Background(), filepath.Join(dl.Config.prefixPath, target), &directory.RenameOptions{
		CPKInfo: dl.datalakeCPKOpt,
	})
	if err != nil {
		serr := storeDatalakeErrToErr(err)
		switch serr {
		case ErrFileNotFound:
			log.Err("Datalake::RenameDirectory : %s does not exist", source)
			return syscall.ENOENT
		case ErrPathTooDeep:
			log.Err("Datalake::RenameDirectory : Path is too deep for %s -> %s [%s]", source, target, err.Error())
			return syscall.ENAMETOOLONG
		default:
			log.Err("Datalake::RenameDirectory : Failed to rename directory %s to %s [%s]", source, target, err.Error())
			return err
		}
	}

	return nil
}

// GetAttr : Retrieve attributes of the path
func (dl *Datalake) GetAttr(name string) (blobAttr *internal.ObjAttr, err error) {
	log.Trace("Datalake::GetAttr : name %s", name)

	fileClient := dl.Filesystem.NewFileClient(filepath.Join(dl.Config.prefixPath, name))
	prop, err := fileClient.GetProperties(context.Background(), &file.GetPropertiesOptions{
		CPKInfo: dl.datalakeCPKOpt,
	})
	if err != nil {
		e := storeDatalakeErrToErr(err)
		switch e {
		case ErrInvalidArgument:
			log.Err("Datalake::GetAttr : Storage rejected path name %s [%s]", name, err.Error())
			return blobAttr, syscall.EINVAL
		case ErrFileNotFound:
			return blobAttr, syscall.ENOENT
		case InvalidPermission:
			log.Err("Datalake::GetAttr : Insufficient permissions for %s [%s]", name, err.Error())
			return blobAttr, syscall.EACCES
		default:
			log.Err("Datalake::GetAttr : Failed to get path properties for %s [%s]", name, err.Error())
			return blobAttr, err
		}
	}

	if prop.Permissions == nil {
		// Only accounts with a hierarchical namespace return the permissions of a path
		log.Err("Datalake::GetAttr : No permissions returned for %s, check that the account has a hierarchical namespace", name)
		return blobAttr, fmt.Errorf("no permissions returned for %s, check that the account has a hierarchical namespace", name)
	}

	mode, err := getFileMode(*prop.Permissions)
	if err != nil {
		log.Err("Datalake::GetAttr : Failed to get file mode for %s [%s]", name, err.Error())
		return blobAttr, err
	}

	lmt := derefOr(prop.LastModified, time.Time{})
	blobAttr = &internal.ObjAttr{
		Path:   name,
		Name:   filepath.Base(name),
		Size:   derefOr(prop.ContentLength, 0),
		Mode:   mode,
		Mtime:  lmt,
		Atime:  lmt,
		Ctime:  lmt,
		Crtime: lmt,
		Flags:  internal.NewFileBitMap(),
		ETag:   sanitizeEtag(prop.ETag),
		Properties: newBlobProperties(name, prop.ContentType, prop.ContentEncoding, prop.ContentLanguage,
			prop.ContentDisposition, prop.CacheControl),
	}
	parseMetadata(blobAttr, prop.Metadata)

	if derefOr(prop.ResourceType, "") == "directory" {
		blobAttr.Flags = internal.NewDirBitMap()
		blobAttr.Mode = blobAttr.Mode | os.ModeDir
	}

	if dl.Config.honourACL && dl.Config.authConfig.ObjectID != "" {
		acl, err := fileClient.GetAccessControl(context.Background(), nil)
		if err != nil {
			// Just ignore the error here as rest of the attributes have been retrieved
			log.Err("Datalake::GetAttr : Failed to get ACL for %s [%s]", name, err.Error())
		} else if acl.ACL == nil || acl.Owner == nil {
			log.Err("Datalake::GetAttr : No ACL or owner returned for %s", name)
		} else {
			mode, err := getFileModeFromACL(dl.Config.authConfig.ObjectID, *acl.ACL, *acl.Owner)
			if err != nil {
				log.Err("Datalake::GetAttr : Failed to get file mode from ACL for %s [%s]", name, err.Error())
			} else {
				blobAttr.Mode = mode
			}
		}
	}

	if dl.Config.filter != nil {
		filterAttr := &blobfilter.BlobAttr{
			Name:  blobAttr.Name,
			Mtime: blobAttr.Mtime,
			Size:  blobAttr.Size,
		}
		if dl.Config.filterHasTag && !blobAttr.IsDir() {
			tagResp, err := fileClient.GetTags(context.Background(), nil)
			if err != nil {
				log.Err("Datalake::GetAttr : Failed to get tags for %s [%s]", name, err.Error())
				return blobAttr, syscall.EACCES
			}
			filterAttr.Tags = parseBlobTags(&tagResp.BlobTags)
		}
		if !dl.Config.filter.IsAcceptable(filterAttr) {
			log.Debug("Datalake::GetAttr : Filtered out %s", name)
			return nil, syscall.ENOENT
		}
	}

	return blobAttr, nil
}

// List : Get a list of path matching the given prefix
// This fetches the list using a marker so the caller code should handle marker logic
// If count=0 - fetch max entries
func (dl *Datalake) List(prefix string, marker *string, count int32) ([]*internal.ObjAttr, *string, error) {
	return dl.BlockBlob.List(prefix, marker, count)
}

// ReadToFile : Download a file to a local file
func (dl *Datalake) ReadToFile(name string, offset int64, count int64, fi *os.File) (err error) {
	return dl.BlockBlob.ReadToFile(name, offset, count, fi)
}

// ReadBuffer : Download a specific range from a file to a buffer
func (dl *Datalake) ReadBuffer(name string, offset int64, length int64) ([]byte, error) {
	return dl.BlockBlob.ReadBuffer(name, offset, length)
}

// ReadInBuffer : Download specific range from a file to a user provided buffer
func (dl *Datalake) ReadInBuffer(name string, offset int64, length int64, data []byte, etag *string) (int, error) {
	return dl.BlockBlob.ReadInBuffer(name, offset, length, data, etag)
}

// keepingACL : Run an upload that replaces the file of the given name. File in DataLake may have permissions and ACL
// set, and the upload overrides them. So with preserve-acl, get the existing ACL and set it back after the upload.
// ACL failures are best-effort: callers may have permission to write data but not to set ACLs.
func (dl *Datalake) keepingACL(name string, upload func() error) error {
	if !dl.Config.preserveACL {
		return upload()
	}

	var acl = ""
	fileClient := dl.Filesystem.NewFileClient(filepath.Join(dl.Config.prefixPath, name))
	resp, err := fileClient.GetAccessControl(context.Background(), nil)
	if err != nil {
		log.Err("Datalake::keepingACL : Failed to get ACLs for file %s [%s]", name, err.Error())
	} else if resp.ACL != nil {
		acl = *resp.ACL
	}

	// Upload the file, which will override the permissions and ACL
	uploadErr := upload()

	if uploadErr == nil && acl != "" {
		// Cannot set both permissions and ACL in one call. ACL includes permission as well so just setting those back
		// Just setting up the permissions will delete existing ACLs applied on the blob so do not convert this code to
		// just set the permissions.
		_, err := fileClient.SetAccessControl(context.Background(), &file.SetAccessControlOptions{
			ACL: &acl,
		})

		if err != nil {
			log.Err("Datalake::keepingACL : Failed to set ACL for %s [%s]", name, err.Error())
		}
	}

	return uploadErr
}

// WriteFromFile : Upload local file to file
func (dl *Datalake) WriteFromFile(name string, metadata map[string]*string, props *internal.BlobProperties, fi *os.File) error {
	return dl.keepingACL(name, func() error {
		return dl.BlockBlob.WriteFromFile(name, metadata, props, fi)
	})
}

// WriteFromBuffer : Upload from a buffer to a file
func (dl *Datalake) WriteFromBuffer(name string, metadata map[string]*string, data []byte) error {
	return dl.BlockBlob.WriteFromBuffer(name, metadata, data)
}

// Write : Write to a file at given offset
func (dl *Datalake) Write(options *internal.WriteFileOptions) error {
	return dl.BlockBlob.Write(options)
}

func (dl *Datalake) StageAndCommit(name string, bol *common.BlockOffsetList, metadata map[string]*string, props *internal.BlobProperties) error {
	return dl.BlockBlob.StageAndCommit(name, bol, metadata, props)
}

func (dl *Datalake) GetFileBlockOffsets(name string) (*common.BlockOffsetList, error) {
	return dl.BlockBlob.GetFileBlockOffsets(name)
}

// TruncateFile : Truncate a file. Truncates that upload the file again with Put Blob reset its ACL, as file uploads do.
func (dl *Datalake) TruncateFile(options internal.TruncateFileOptions) error {
	return dl.BlockBlob.truncateFile(options, dl.keepingACL)
}

// ChangeMod : Change mode of a path
func (dl *Datalake) ChangeMod(name string, mode os.FileMode) error {
	return dl.changeMod(name, mode, nil)
}

func (dl *Datalake) changeMod(name string, mode os.FileMode, etag *azcore.ETag) error {
	log.Trace("Datalake::ChangeMod : Change mode of file %s to %s", name, mode)
	fileClient := dl.Filesystem.NewFileClient(filepath.Join(dl.Config.prefixPath, name))

	/*
		// If we need to call the ACL set api then we need to get older acl string here
		// and create new string with the username included in the string
		// Keeping this code here so in future if its required we can get the string and manipulate

		currPerm, err := fileURL.getACL(context.Background())
		e := storeDatalakeErrToErr(err)
		if e == ErrFileNotFound {
			return syscall.ENOENT
		} else if err != nil {
			log.Err("Datalake::ChangeMod : Failed to get mode of file %s [%s]", name, err.Error())
			return err
		}
	*/

	newPerm := getACLPermissions(mode)
	options := &file.SetAccessControlOptions{
		Permissions: &newPerm,
	}
	if etag != nil {
		options.AccessConditions = &file.AccessConditions{
			ModifiedAccessConditions: &file.ModifiedAccessConditions{IfMatch: etag},
		}
	}
	_, err := fileClient.SetAccessControl(context.Background(), options)
	if err != nil {
		log.Err("Datalake::ChangeMod : Failed to change mode of file %s to %s [%s]", name, mode, err.Error())
		// The DFS endpoint can reject a path that the Blob endpoint accepted. Match the SDK
		// error code before conversion so this mapping does not depend on storeDatalakeErrToErr.
		if datalakeerror.HasCode(err, datalakeerror.InvalidURI, datalakeerror.OutOfRangeInput) {
			return errors.Join(syscall.EINVAL, err)
		}
		e := storeDatalakeErrToErr(err)
		switch e {
		case ErrFileNotFound:
			return syscall.ENOENT
		case InvalidPermission:
			return syscall.EACCES
		default:
			return err
		}
	}

	return nil
}

// ChangeOwner : Change owner of a path
func (dl *Datalake) ChangeOwner(name string, _ int, _ int) error {
	log.Trace("Datalake::ChangeOwner : name %s", name)

	if dl.Config.ignoreAccessModifiers {
		// for operations like git clone where transaction fails if chown is not successful
		// return success instead of ENOSYS
		return nil
	}

	// TODO: This is not supported for now.
	// fileURL := dl.Filesystem.NewRootDirectoryURL().NewFileURL(filepath.Join(dl.Config.prefixPath, name))
	// group := strconv.Itoa(gid)
	// owner := strconv.Itoa(uid)
	// _, err := fileURL.SetAccessControl(context.Background(), azbfs.BlobFSAccessControl{Group: group, Owner: owner})
	// e := storeDatalakeErrToErr(err)
	// if e == ErrFileNotFound {
	// 	return syscall.ENOENT
	// } else if err != nil {
	// 	log.Err("Datalake::ChangeOwner : Failed to change ownership of file %s to %s [%s]", name, mode, err.Error())
	// 	return err
	// }
	return syscall.ENOTSUP
}

// GetCommittedBlockList : Get the list of committed blocks
func (dl *Datalake) GetCommittedBlockList(name string) (*internal.CommittedBlockList, error) {
	return dl.BlockBlob.GetCommittedBlockList(name)
}

// StageBlock : stages a block and returns its blockid
func (dl *Datalake) StageBlock(name string, data []byte, id string) error {
	return dl.BlockBlob.StageBlock(name, data, id)
}

// CommitBlocks : persists the block list
// CommitBlocks : Commit a block list to a file. Unlike Put Blob, Put Block List keeps the ACL of the file.
func (dl *Datalake) CommitBlocks(name string, blockList []string, newEtag *string, metadata map[string]*string, props *internal.BlobProperties) error {
	return dl.BlockBlob.CommitBlocks(name, blockList, newEtag, metadata, props)
}

func (dl *Datalake) SetFilter(filter string) error {
	if filter == "" {
		dl.Config.filter = nil
		dl.Config.filterHasTag = false
	} else {
		dl.Config.filter = &blobfilter.BlobFilter{}
		err := dl.Config.filter.Configure(filter)
		if err != nil {
			return err
		}
		dl.Config.filterHasTag = filterReferencesTag(filter)
	}

	return dl.BlockBlob.SetFilter(filter)
}
