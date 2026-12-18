// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package azstorage

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	azlog "github.com/Azure/azure-sdk-for-go/sdk/azcore/log"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/service"
	serviceBfs "github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/service"
	"github.com/Azure/azure-storage-fuse/v2/common"
	"github.com/Azure/azure-storage-fuse/v2/common/log"
	"github.com/Azure/azure-storage-fuse/v2/internal"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azdatalake/datalakeerror"
)

//    ----------- Helper to create pipeline options ---------------

var UserAgent = func() string {
	return "Azure-Storage-Fuse/" + common.Blobfuse2Version
}

const (
	Timeout                time.Duration = 30 * time.Second
	KeepAlive              time.Duration = 30 * time.Second
	DualStack              bool          = true
	MaxIdleConns           int           = 0 // No limit
	MaxIdleConnsPerHost    int           = 200
	MaxConnsPerHost        int           = 300
	IdleConnTimeout        time.Duration = 90 * time.Second
	TLSHandshakeTimeout    time.Duration = 10 * time.Second
	ExpectContinueTimeout  time.Duration = 1 * time.Second
	DisableKeepAlives      bool          = false
	DisableCompression     bool          = true
	MaxResponseHeaderBytes int64         = 0

	X_Ms_Range  string = "x-ms-range"
	RangeHeader string = "Range"
)

// getAzStorageClientOptions : Create client options based on the config
func getAzStorageClientOptions(conf *AzStorageConfig) (azcore.ClientOptions, error) {
	retryOptions := policy.RetryOptions{
		MaxRetries:    conf.maxRetries,                                 // Try at most 3 times to perform the operation (set to 1 to disable retries)
		TryTimeout:    time.Second * time.Duration(conf.maxTimeout),    // Maximum time allowed for any single try
		RetryDelay:    time.Second * time.Duration(conf.backoffTime),   // Backoff amount for each retry (exponential or linear)
		MaxRetryDelay: time.Second * time.Duration(conf.maxRetryDelay), // Max delay between retries
	}

	telemetryValue := conf.telemetry
	if telemetryValue != "" {
		telemetryValue += " "
	}
	telemetryValue += UserAgent() + " (" + common.GetCurrentDistro() + ")"
	telemetryPolicy := newBlobfuseTelemetryPolicy(telemetryValue)

	logOptions := getSDKLogOptions()

	transportOptions, err := newBlobfuse2HttpClient(conf)
	if err != nil {
		log.Err("utils::getAzStorageClientOptions : Failed to create transport client [%s]", err.Error())
	}

	perCallPolicies := []policy.Policy{telemetryPolicy}

	serviceApiVersion := os.Getenv("AZURE_STORAGE_SERVICE_API_VERSION")
	if serviceApiVersion != "" {
		// We need to override the service version
		perCallPolicies = append(perCallPolicies, newServiceVersionPolicy(serviceApiVersion))
	}

	perRetryPolicies := []policy.Policy{}
	if conf.capMbpsRead > 0 || conf.capIOps > 0 {
		// Convert Mbps to Bytes/sec: 1 Mbps = (1024* 1024) / 8 = 131072 Bytes/sec
		bytesPerSec := conf.capMbpsRead * 131072
		perRetryPolicies = append(perRetryPolicies, newRateLimitingPolicy(bytesPerSec, conf.capIOps))
	}

	return azcore.ClientOptions{
		Retry:            retryOptions,
		Logging:          logOptions,
		PerCallPolicies:  perCallPolicies,
		PerRetryPolicies: perRetryPolicies,
		Transport:        transportOptions,
	}, err
}

// getAzBlobServiceClientOptions : Create azblob service client options based on the config
func getAzBlobServiceClientOptions(conf *AzStorageConfig) (*service.ClientOptions, error) {
	opts, err := getAzStorageClientOptions(conf)
	return &service.ClientOptions{
		ClientOptions: opts,
	}, err
}

// getAzDatalakeServiceClientOptions : Create azdatalake service client options based on the config
func getAzDatalakeServiceClientOptions(conf *AzStorageConfig) (*serviceBfs.ClientOptions, error) {
	opts, err := getAzStorageClientOptions(conf)
	return &serviceBfs.ClientOptions{
		ClientOptions: opts,
	}, err
}

// getLogOptions : to configure the SDK logging policy
func getSDKLogOptions() policy.LogOptions {
	// If BLOBFUSE_DISABLE_SDK_LOG env var is set to true, then disable the SDK logging
	if os.Getenv("BLOBFUSE_DISABLE_SDK_LOG") == "true" {
		return policy.LogOptions{}
	}

	if log.GetType() == "silent" || log.GetLogLevel() < common.ELogLevel.LOG_DEBUG() {
		return policy.LogOptions{}
	} else {
		// add headers and query params which should be logged and not redacted
		return policy.LogOptions{
			AllowedHeaders:     allowedHeaders,
			AllowedQueryParams: allowedQueryParams,
		}
	}
}

// setSDKLogListener : log the requests and responses.
// It is disabled if,
//   - logging type is silent
//   - logging level is less than debug
func setSDKLogListener() {
	if os.Getenv("BLOBFUSE_DISABLE_SDK_LOG") == "true" || log.GetType() == "silent" || log.GetLogLevel() < common.ELogLevel.LOG_DEBUG() {
		// reset listener
		azlog.SetListener(nil)
	} else {
		azlog.SetListener(func(cls azlog.Event, msg string) {
			log.Debug("SDK(%s) : %s", cls, msg)
		})
	}
}

// Create an HTTP Client with configured proxy
func newBlobfuse2HttpClient(conf *AzStorageConfig) (*http.Client, error) {
	var ProxyURL func(req *http.Request) (*url.URL, error)
	if conf.proxyAddress == "" {
		ProxyURL = http.ProxyFromEnvironment
	} else {
		u, err := url.Parse(conf.proxyAddress)
		if err != nil {
			log.Err("utils::newBlobfuse2HttpClient : Failed to parse proxy : %s [%s]", conf.proxyAddress, err.Error())
			return nil, err
		}
		ProxyURL = http.ProxyURL(u)
	}

	return &http.Client{
		Transport: &http.Transport{
			Proxy: ProxyURL,
			// We use Dial instead of DialContext as DialContext has been reported to cause slower performance.
			Dial /*Context*/ : (&net.Dialer{
				Timeout:   Timeout,
				KeepAlive: KeepAlive,
				DualStack: DualStack,
			}).Dial, /*Context*/
			MaxIdleConns:          MaxIdleConns, // No limit
			MaxIdleConnsPerHost:   MaxIdleConnsPerHost,
			MaxConnsPerHost:       MaxConnsPerHost,
			IdleConnTimeout:       IdleConnTimeout,
			TLSHandshakeTimeout:   TLSHandshakeTimeout,
			ExpectContinueTimeout: ExpectContinueTimeout,
			DisableKeepAlives:     DisableKeepAlives,
			// Always disable automatic HTTP decompression: Azure Storage returns stored
			// Content-Encoding headers on HTTP 206 byte-range responses while slicing
			// compressed bytes, and azblob rewrites Range to x-ms-range so net/http
			// cannot suppress gzip negotiation on ranged reads.
			DisableCompression:     true,
			MaxResponseHeaderBytes: MaxResponseHeaderBytes,
		},
	}, nil
}

// getCloudConfiguration : returns cloud configuration type on the basis of endpoint
func getCloudConfiguration(endpoint string) cloud.Configuration {
	if strings.Contains(endpoint, "core.chinacloudapi.cn") {
		return cloud.AzureChina
	} else if strings.Contains(endpoint, "core.usgovcloudapi.net") {
		return cloud.AzureGovernment
	} else {
		return cloud.AzurePublic
	}
}

// ----------- Store error code handling ---------------
const (
	ErrNoErr uint16 = iota
	ErrUnknown
	ErrFileNotFound
	ErrFileAlreadyExists
	InvalidRange
	BlobIsUnderLease
	InvalidPermission
	ErrPathTooDeep
	ErrInvalidArgument
	ErrDirectoryNotEmpty
)

// Error codes of a non-recursive delete of a directory that has children, which the SDK has no constants for.
// DeleteDirectory sends its request to the DFS endpoint, which answers with directoryNotEmpty. The Blob endpoint
// answers with directoryIsNotEmpty, which is mapped too in case a request ever goes there.
const (
	directoryNotEmpty   datalakeerror.StorageErrorCode = "DirectoryNotEmpty"
	directoryIsNotEmpty datalakeerror.StorageErrorCode = "DirectoryIsNotEmpty"
)

// For detailed error list refer below link,
// https://github.com/Azure/azure-sdk-for-go/blob/main/sdk/storage/azblob/bloberror/error_codes.go
// Convert blob storage error to common errors
func storeBlobErrToErr(err error) uint16 {
	var respErr *azcore.ResponseError
	errors.As(err, &respErr)

	if respErr != nil {
		switch (bloberror.Code)(respErr.ErrorCode) {
		case bloberror.BlobAlreadyExists:
			return ErrFileAlreadyExists
		case bloberror.BlobNotFound:
			return ErrFileNotFound
		case bloberror.InvalidRange:
			return InvalidRange
		case bloberror.LeaseIDMissing:
			return BlobIsUnderLease
		case bloberror.InsufficientAccountPermissions, bloberror.AuthorizationPermissionMismatch:
			return InvalidPermission
		case bloberror.InvalidURI, bloberror.InvalidQueryParameterValue:
			return ErrInvalidArgument
		default:
			return ErrUnknown
		}
	}
	return ErrNoErr
}

// Convert datalake storage error to common errors
func storeDatalakeErrToErr(err error) uint16 {
	var respErr *azcore.ResponseError
	errors.As(err, &respErr)

	if respErr != nil {
		switch (datalakeerror.StorageErrorCode)(respErr.ErrorCode) {
		case datalakeerror.PathAlreadyExists:
			return ErrFileAlreadyExists
		case datalakeerror.PathNotFound:
			return ErrFileNotFound
		case datalakeerror.SourcePathNotFound:
			return ErrFileNotFound
		case datalakeerror.LeaseIDMissing:
			return BlobIsUnderLease
		case datalakeerror.AuthorizationPermissionMismatch:
			return InvalidPermission
		case datalakeerror.PathIsTooDeep:
			return ErrPathTooDeep
		case directoryNotEmpty, directoryIsNotEmpty:
			return ErrDirectoryNotEmpty
		case datalakeerror.InvalidURI, datalakeerror.InvalidQueryParameterValue:
			return ErrInvalidArgument
		default:
			return ErrUnknown
		}
	}
	return ErrNoErr
}

//	----------- Metadata handling  ---------------
//
// parseMetadata : Parse the metadata of a given path and populate its attributes
func parseMetadata(attr *internal.ObjAttr, metadata map[string]*string) {
	// Save the metadata in attributes so that later if someone wants to add anything it can work
	attr.Metadata = metadata
	for k, v := range metadata {
		if v != nil {
			if strings.ToLower(k) == folderKey && *v == "true" {
				attr.Flags = internal.NewDirBitMap()
				attr.Mode = attr.Mode | os.ModeDir
			} else if strings.ToLower(k) == symlinkKey && *v == "true" {
				attr.Flags = internal.NewSymlinkBitMap()
				attr.Mode = attr.Mode | os.ModeSymlink
			}
		}
	}
}

//    ----------- Content-type handling  ---------------

// ContentTypeMap : Store file extension to content-type mapping
var ContentTypes = map[string]string{
	".css":  "text/css",
	".pdf":  "application/pdf",
	".xml":  "text/xml",
	".csv":  "text/csv",
	".json": "application/json",
	".rtf":  "application/rtf",
	".txt":  "text/plain",
	".java": "text/plain",
	".dat":  "text/plain",

	".htm":  "text/html",
	".html": "text/html",

	".gif":  "image/gif",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".png":  "image/png",
	".bmp":  "image/bmp",

	".js":   "application/javascript",
	".mjs":  "application/javascript",
	".svg":  "image/svg+xml",
	".wasm": "application/wasm",
	".webp": "image/webp",

	".wav":  "audio/wav",
	".mp3":  "audio/mpeg",
	".mpeg": "video/mpeg",
	".aac":  "audio/aac",
	".avi":  "video/x-msvideo",
	".m3u8": "application/x-mpegURL",
	".ts":   "video/MP2T",
	".mid":  "audio/midiaudio/x-midi",
	".3gp":  "video/3gpp",
	".mp4":  "video/mp4",

	".doc":  "application/msword",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".ppt":  "application/vnd.ms-powerpoint",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".xls":  "application/vnd.ms-excel",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",

	".gz":   "application/x-gzip",
	".jar":  "application/java-archive",
	".rar":  "application/vnd.rar",
	".tar":  "application/x-tar",
	".zip":  "application/x-zip-compressed",
	".7z":   "application/x-7z-compressed",
	".3g2":  "video/3gpp2",
	".usdz": "application/zip",

	".sh":  "application/x-sh",
	".exe": "application/x-msdownload",
	".dll": "application/x-msdownload",
}

// defaultContentType is the content type of a blob whose type is not known.
const defaultContentType = "application/octet-stream"

// getContentType : Based on the file extension retrieve the content type to be set
func getContentType(key string) string {
	value, found := ContentTypes[strings.ToLower(filepath.Ext(key))]
	if found {
		return value
	}
	return defaultContentType
}

// newBlobProperties omits properties that an upload would reproduce from the name alone.
func newBlobProperties(name string, contentType, contentEncoding, contentLanguage, contentDisposition, cacheControl *string) *internal.BlobProperties {
	value := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	props := internal.BlobProperties{
		ContentType:        value(contentType),
		ContentEncoding:    value(contentEncoding),
		ContentLanguage:    value(contentLanguage),
		ContentDisposition: value(contentDisposition),
		CacheControl:       value(cacheControl),
	}
	if props == (internal.BlobProperties{ContentType: props.ContentType}) &&
		(props.ContentType == "" || props.ContentType == defaultContentType || props.ContentType == getContentType(name)) {
		return nil
	}
	return &props
}

// blobHTTPHeaders : HTTP properties to upload the content of a blob with. Uploads replace all of them, so a blob keeps
// the properties that it has, which props holds. A new blob, with nil props, gets the content type of the extension of
// its name, as does a blob whose content type is empty or the default one.
func blobHTTPHeaders(name string, props *internal.BlobProperties) *blob.HTTPHeaders {
	headers := &blob.HTTPHeaders{BlobContentType: to.Ptr(getContentType(name))}
	if props == nil {
		return headers
	}

	optional := func(s string) *string {
		if s == "" {
			return nil
		}
		return to.Ptr(s)
	}
	if props.ContentType != "" && props.ContentType != defaultContentType {
		headers.BlobContentType = to.Ptr(props.ContentType)
	}
	headers.BlobContentEncoding = optional(props.ContentEncoding)
	headers.BlobContentLanguage = optional(props.ContentLanguage)
	headers.BlobContentDisposition = optional(props.ContentDisposition)
	headers.BlobCacheControl = optional(props.CacheControl)
	return headers
}

func populateContentType(newSet string) error { //nolint
	var data map[string]string
	if err := json.Unmarshal([]byte(newSet), &data); err != nil {
		log.Err("Failed to parse config file : %s [%s]", newSet, err.Error())
		return err
	}

	// We can simply append the new data to end of the map
	// however there may be conflicting keys and hence we need to merge manually
	//ContentTypeMap = append(ContentTypeMap, data)
	maps.Copy(ContentTypes, data)
	return nil
}

//	----------- Blob access tier type conversion  ---------------
//
// AccessTierMap : Store config to access tier mapping
var AccessTiers = map[string]blob.AccessTier{
	"hot":     blob.AccessTierHot,
	"cool":    blob.AccessTierCool,
	"cold":    blob.AccessTierCold,
	"archive": blob.AccessTierArchive,
	"p4":      blob.AccessTierP4,
	"p6":      blob.AccessTierP6,
	"p10":     blob.AccessTierP10,
	"p15":     blob.AccessTierP15,
	"p20":     blob.AccessTierP20,
	"p30":     blob.AccessTierP30,
	"p40":     blob.AccessTierP40,
	"p50":     blob.AccessTierP50,
	"p60":     blob.AccessTierP60,
	"p70":     blob.AccessTierP70,
	"p80":     blob.AccessTierP80,
	"premium": blob.AccessTierPremium,
}

func getAccessTierType(name string) *blob.AccessTier {
	if name == "" {
		return nil
	}

	value, found := AccessTiers[strings.ToLower(name)]
	if found {
		return &value
	}
	return nil
}

// Called by x method
func getACLPermissions(mode os.FileMode) string {
	// Format for ACL and Permission string is different
	// ACL:"user::rwx,user:<id>:rwx,group::rwx,mask::rwx,other::rwx"
	// Permissions:"rwxrwxrwx+"
	// If we call the set ACL without giving user then all other principals will be removed.
	var sb strings.Builder
	writePermission(&sb, mode&(1<<8) != 0, 'r')
	writePermission(&sb, mode&(1<<7) != 0, 'w')
	writePermission(&sb, mode&(1<<6) != 0, 'x')
	writePermission(&sb, mode&(1<<5) != 0, 'r')
	writePermission(&sb, mode&(1<<4) != 0, 'w')
	writePermission(&sb, mode&(1<<3) != 0, 'x')
	writePermission(&sb, mode&(1<<2) != 0, 'r')
	writePermission(&sb, mode&(1<<1) != 0, 'w')
	writePermission(&sb, mode&(1<<0) != 0, 'x')
	return sb.String()
}

func writePermission(sb *strings.Builder, permitted bool, permission rune) {
	if permitted {
		sb.WriteRune(permission)
	} else {
		sb.WriteRune('-')
	}
}

// Called by x method
// How to interpret the mask and name user acl : https://learn.microsoft.com/en-us/azure/storage/blobs/data-lake-storage-access-control
func getFileModeFromACL(objid string, acl string, owner string) (os.FileMode, error) {
	if acl == "" {
		return 0, fmt.Errorf("empty permissions from the service")
	}

	// Sample string : user::rwx,user:objid1:r--,user:objid2:r--,group::r--,mask::r-x,other::rwx
	// Map each entry to its permissions by everything before the last ':', e.g. "user:" for the owner and
	// "user:objid1" for a named user. Default entries apply to the children of a directory, not to the path itself.
	entries := make(map[string]string)
	for entry := range strings.SplitSeq(acl, ",") {
		idx := strings.LastIndexByte(entry, ':')
		if idx < 0 || strings.HasPrefix(entry, "default:") {
			continue
		}
		entries[entry[:idx]] = entry[idx+1:]
	}

	var user string
	if owner == objid {
		// Owner of this blob is the authenticated object id so take the user permissions from the ACL directly
		user = entries["user:"]
	} else if named, found := entries["user:"+objid]; found {
		// The mask limits the permissions of a named user
		user = maskPermissions(named, entries["mask:"])
	} else {
		// Owner of this blob is not the authenticated object id, and the ACL has no entry for it either
		user = "---"
	}

	permissions := []string{user, entries["group:"], entries["other:"]}
	for _, p := range permissions {
		if len(p) != 3 {
			return 0, fmt.Errorf("unexpected ACL from the service: %s", acl)
		}
	}

	return getFileMode(strings.Join(permissions, ""))
}

// maskPermissions keeps a permission of perm only if mask grants it as well. An empty mask keeps all of perm.
func maskPermissions(perm string, mask string) string {
	if len(mask) != len(perm) {
		return perm
	}

	masked := []byte(perm)
	for i := range masked {
		if mask[i] == '-' {
			masked[i] = '-'
		}
	}
	return string(masked)
}

// Called by x method
func getFileMode(permissions string) (os.FileMode, error) {
	var mode os.FileMode = 0
	if permissions == "" {
		return mode, nil
	}

	// Expect service to return a 9 char string with r, w, x, or -
	const rwx = "rwxrwxrwx"
	if len(rwx) > len(permissions) {
		log.Err("utils::getFileMode : Unexpected length of permissions from the service %d: %s", len(permissions), permissions)
		return 0, fmt.Errorf("unexpected length of permissions from the service %d: %s", len(permissions), permissions)
	} else if len(rwx) < len(permissions) {
		log.Debug("utils::getFileMode : Unexpected permissions from the service: %s", permissions)
	}

	for i, c := range rwx {
		if permissions[i] == byte(c) {
			mode |= 1 << uint(9-1-i)
		} else if permissions[i] != byte('-') {
			log.Debug("utils::getFileMode : Unexpected permissions from the service at character %d: %s", i, permissions)
		}
	}
	return mode, nil
}

// removePrefixPath removes the given prefixPath from the beginning of path,
// if it exists, and returns the resulting string without leading slashes.
func removePrefixPath(prefixPath, path string) string {
	if prefixPath == "" {
		return path
	}
	path = strings.TrimPrefix(path, prefixPath)
	return strings.TrimPrefix(path, "/")
}

func sanitizeSASKey(key string) string {
	if key == "" {
		return key
	}

	if key[0] != '?' {
		return ("?" + key)
	}

	return key
}

func autoDetectAuthMode(opt AzStorageOptions) string {
	if opt.ApplicationID != "" || opt.ResourceID != "" || opt.ObjectID != "" {
		return "msi"
	} else if opt.AccountKey != "" {
		return "key"
	} else if opt.SaSKey != "" {
		return "sas"
	} else if opt.ClientID != "" || opt.ClientSecret != "" || opt.TenantID != "" {
		return "spn"
	}

	return "msi"
}

func removeLeadingSlashes(s string) string {
	for strings.HasPrefix(s, "/") {
		s = strings.TrimLeft(s, "/")
	}
	return s
}

// modifyLMTandEtag : Update the attributes of a renamed file with the Last-Modified and ETag of the response. Without a
// Last-Modified the times are kept, but the ETag is updated anyway, because block_cache compares it with downloads.
func modifyLMTandEtag(attr *internal.ObjAttr, lmt *time.Time, ETag string) {
	if attr == nil {
		return
	}
	if lmt != nil {
		attr.Atime = *lmt
		attr.Mtime = *lmt
		attr.Ctime = *lmt
	}
	attr.ETag = ETag
}

// derefOr returns the value that p points to, or fallback if p is nil.
func derefOr[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}
	return *p
}

func sanitizeEtag(ETag *azcore.ETag) string {
	if ETag != nil {
		return strings.Trim(string(*ETag), `"`)
	}
	return ""
}

// parseRangeHeader parses the x-ms-range header and returns the size of the range requested.
// Examples of x-ms-range header:
//
//	bytes=0-499       --> returns 500
//	bytes=500-999     --> returns 500
//	bytes=500-        --> returns error (open ended range)
//	bytes=-500        --> returns error
//	bytes=1000-500    --> returns error (invalid range)
func parseRangeHeader(rangeHeader string) (int64, error) {
	if rangeHeader == "" {
		return 0, fmt.Errorf("empty x-ms-range header")
	}

	unit, ranges, ok := strings.Cut(rangeHeader, "=")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return 0, fmt.Errorf("invalid x-ms-range header format %s", rangeHeader)
	}

	parts := strings.Split(ranges, "-")
	if len(parts) != 2 {
		return 0, fmt.Errorf("invalid x-ms-range header format %s", rangeHeader)
	}

	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, err
	}

	// Open ended range
	if parts[1] == "" {
		return 0, fmt.Errorf("invalid x-ms-range header format %s, open ended range not supported", rangeHeader)
	}

	end, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, err
	}

	// Invalid range
	if end < start {
		return 0, fmt.Errorf("invalid range %s", rangeHeader)
	}

	return end - start + 1, nil
}

// parseBlobTags converts the SDK BlobTags into a flat map suitable for the
// blobfilter package. Returns nil if no tag set is present.
func parseBlobTags(tags *container.BlobTags) map[string]string {
	if tags == nil || len(tags.BlobTagSet) == 0 {
		return nil
	}

	blobtags := make(map[string]string, len(tags.BlobTagSet))
	for _, tag := range tags.BlobTagSet {
		if tag == nil || tag.Key == nil || tag.Value == nil {
			continue
		}
		blobtags[*tag.Key] = *tag.Value
	}

	return blobtags
}
