// Package api has type definitions for the China Mobile Cloud (139 Yun) API.
package api

import "encoding/xml"

// Item type values returned in listings.
const (
	TypeFile   = "file"
	TypeFolder = "folder"
)

// BaseResp is the envelope every personal cloud API call responds with.
type BaseResp struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// UserInfo identifies the account when asking for the personal cloud host.
type UserInfo struct {
	UserType    int    `json:"userType"`
	AccountType int    `json:"accountType"`
	AccountName string `json:"accountName"`
}

// RoutePolicyReq asks which host serves the personal cloud for an account.
type RoutePolicyReq struct {
	UserInfo    UserInfo `json:"userInfo"`
	ModAddrType int      `json:"modAddrType"`
}

// RoutePolicy is one entry of the routing policy list.
type RoutePolicy struct {
	ModName  string `json:"modName"`
	HttpsUrl string `json:"httpsUrl"`
}

// RoutePolicyResp is the response to RoutePolicyReq.
type RoutePolicyResp struct {
	BaseResp
	Data struct {
		RoutePolicyList []RoutePolicy `json:"routePolicyList"`
	} `json:"data"`
}

// PageInfo is the cursor used to page through a listing.
type PageInfo struct {
	PageCursor string `json:"pageCursor"`
	PageSize   int    `json:"pageSize"`
}

// ListReq lists the contents of a folder.
type ListReq struct {
	ImageThumbnailStyleList []string `json:"imageThumbnailStyleList"`
	OrderBy                 string   `json:"orderBy"`
	OrderDirection          string   `json:"orderDirection"`
	PageInfo                PageInfo `json:"pageInfo"`
	ParentFileId            string   `json:"parentFileId"`
}

// FileItem is one file or folder in a listing.
type FileItem struct {
	FileId    string `json:"fileId"`
	Name      string `json:"name"`
	Size      int64  `json:"size"` // null for folders
	Type      string `json:"type"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
	// ContentHash is the checksum the server holds for this file and
	// ContentHashAlgorithm names the algorithm used. Both are null for
	// folders, and may be null for files the server hasn't hashed.
	ContentHash          string `json:"contentHash"`
	ContentHashAlgorithm string `json:"contentHashAlgorithm"`
}

// IsDir returns true if the item is a folder.
func (item *FileItem) IsDir() bool {
	return item.Type == TypeFolder
}

// ListResp is the response to ListReq.
type ListResp struct {
	BaseResp
	Data struct {
		Items          []FileItem `json:"items"`
		NextPageCursor string     `json:"nextPageCursor"`
	} `json:"data"`
}

// CreateFolderReq creates a folder.
type CreateFolderReq struct {
	ParentFileId   string `json:"parentFileId"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	Type           string `json:"type"`
	FileRenameMode string `json:"fileRenameMode"`
}

// ParallelHashCtx is the offset of a part within the whole file. The
// parallelUpload mode also sends SHA256 state registers here, but uploading
// parts sequentially only needs the offset.
type ParallelHashCtx struct {
	PartOffset int64 `json:"partOffset"`
}

// PartInfo describes one part of a multi part upload.
type PartInfo struct {
	PartNumber      int64           `json:"partNumber"`
	PartSize        int64           `json:"partSize"`
	ParallelHashCtx ParallelHashCtx `json:"parallelHashCtx"`
}

// UploadPartInfo is the signed upload URL of one part.
type UploadPartInfo struct {
	PartNumber int    `json:"partNumber"`
	UploadUrl  string `json:"uploadUrl"`
}

// CreateFileReq creates a file and returns the upload URLs of the first 100
// parts, or nothing at all if the server can de-duplicate the file.
type CreateFileReq struct {
	ContentHash          string     `json:"contentHash"`
	ContentHashAlgorithm string     `json:"contentHashAlgorithm"`
	ContentType          string     `json:"contentType"`
	ParallelUpload       bool       `json:"parallelUpload"`
	PartInfos            []PartInfo `json:"partInfos"`
	Size                 int64      `json:"size"`
	ParentFileId         string     `json:"parentFileId"`
	Name                 string     `json:"name"`
	Type                 string     `json:"type"`
	FileRenameMode       string     `json:"fileRenameMode"`
}

// CreateFileResp is the response to CreateFileReq.
type CreateFileResp struct {
	BaseResp
	Data struct {
		FileId      string           `json:"fileId"`
		FileName    string           `json:"fileName"`
		PartInfos   []UploadPartInfo `json:"partInfos"`
		Exist       bool             `json:"exist"`
		RapidUpload bool             `json:"rapidUpload"`
		UploadId    string           `json:"uploadId"`
	} `json:"data"`
}

// CommonAccountInfo identifies the account for calls which need it.
type CommonAccountInfo struct {
	Account     string `json:"account"`
	AccountType int    `json:"accountType"`
}

// GetUploadUrlReq asks for the upload URLs of parts beyond the first 100.
type GetUploadUrlReq struct {
	FileId            string            `json:"fileId"`
	UploadId          string            `json:"uploadId"`
	PartInfos         []PartInfo        `json:"partInfos"`
	CommonAccountInfo CommonAccountInfo `json:"commonAccountInfo"`
}

// GetUploadUrlResp is the response to GetUploadUrlReq.
type GetUploadUrlResp struct {
	BaseResp
	Data struct {
		FileId    string           `json:"fileId"`
		UploadId  string           `json:"uploadId"`
		PartInfos []UploadPartInfo `json:"partInfos"`
	} `json:"data"`
}

// CompleteReq finishes a multi part upload.
type CompleteReq struct {
	ContentHash          string `json:"contentHash"`
	ContentHashAlgorithm string `json:"contentHashAlgorithm"`
	FileId               string `json:"fileId"`
	UploadId             string `json:"uploadId"`
}

// UpdateReq renames a file or folder.
type UpdateReq struct {
	FileId      string `json:"fileId"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// GetDownloadUrlReq asks for a download URL of a file.
type GetDownloadUrlReq struct {
	FileId string `json:"fileId"`
}

// GetDownloadUrlResp is the response to GetDownloadUrlReq.
type GetDownloadUrlResp struct {
	BaseResp
	Data struct {
		CdnUrl string `json:"cdnUrl"`
		Url    string `json:"url"`
	} `json:"data"`
}

// BatchFileReq is the request used to move files to the recycle bin.
type BatchFileReq struct {
	FileIds []string `json:"fileIds"`
}

// BatchMoveReq moves or copies files and folders into a folder.
type BatchMoveReq struct {
	FileIds        []string `json:"fileIds"`
	ToParentFileId string   `json:"toParentFileId"`
}

// RefreshTokenResp is the XML response of the token refresh endpoint.
type RefreshTokenResp struct {
	XMLName     xml.Name `xml:"root"`
	Return      string   `xml:"return"`
	Token       string   `xml:"token"`
	Expiretime  int32    `xml:"expiretime"`
	AccessToken string   `xml:"accessToken"`
	Desc        string   `xml:"desc"`
}

// ThirdLoginReq is the request body of the single sign on endpoint.
type ThirdLoginReq struct {
	ClientKeyDecrypt string  `json:"clientkey_decrypt"`
	ClientType       string  `json:"clienttype"`
	CpId             string  `json:"cpid"`
	DycPwd           string  `json:"dycpwd"`
	ExtInfo          ExtInfo `json:"extInfo"`
	LoginMode        string  `json:"loginMode"`
	Msisdn           string  `json:"msisdn"`
	PinType          string  `json:"pintype"`
	SecInfo          string  `json:"secinfo"`
	Version          string  `json:"version"`
}

// ExtInfo is the extra information of ThirdLoginReq.
type ExtInfo struct {
	IfOpenAccount string `json:"ifOpenAccount"`
}
