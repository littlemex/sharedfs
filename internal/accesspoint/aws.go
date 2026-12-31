package accesspoint

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3files"
	"github.com/aws/aws-sdk-go-v2/service/s3files/types"
	"github.com/aws/smithy-go"
)

// ErrNotFound is returned by API.Describe for an access point that does not exist.
var ErrNotFound = errors.New("access point not found")

// Request is the access point to make.
type Request struct {
	// Token makes the call idempotent: the request object's UID.
	Token string
	// Name is the access point's Name tag, by which one made and not recorded is found again.
	Name         string
	FileSystemID string
	// Root is the access point's root directory, absolute.
	Root string
	// User, if set, is the POSIX user every operation acts as.
	User *User
	// Create, if set, has the root created with this mode, owned by User, when it is missing.
	Mode string
	Tags map[string]string
}

// User is a POSIX identity.
type User struct{ UID, GID int64 }

// Info is an access point as AWS reports it.
type Info struct {
	ID, FileSystemID, Root string
	User                   *User
	Available              bool
	// Failed: it is in a state it will not leave by itself.
	Failed bool
}

// API is what the controller asks of AWS.
type API interface {
	Create(ctx context.Context, r Request) (id string, err error)
	Describe(ctx context.Context, id string) (Info, error)
	Delete(ctx context.Context, id string) error
	// Find is the id of the access point of the file system with that name, or "".
	Find(ctx context.Context, fileSystemID, name string) (string, error)
}

// S3Files is the API on the AWS SDK.
type S3Files struct{ Client *s3files.Client }

var _ API = S3Files{}

// Create implements API.
func (s S3Files) Create(ctx context.Context, r Request) (string, error) {
	in := &s3files.CreateAccessPointInput{
		FileSystemId:  aws.String(r.FileSystemID),
		ClientToken:   aws.String(r.Token),
		RootDirectory: &types.RootDirectory{Path: aws.String(r.Root)},
	}
	if r.User != nil {
		in.PosixUser = &types.PosixUser{Uid: aws.Int64(r.User.UID), Gid: aws.Int64(r.User.GID)}
		if r.Mode != "" {
			in.RootDirectory.CreationPermissions = &types.CreationPermissions{
				OwnerUid: aws.Int64(r.User.UID), OwnerGid: aws.Int64(r.User.GID), Permissions: aws.String(r.Mode),
			}
		}
	}
	in.Tags = append(in.Tags, types.Tag{Key: aws.String("Name"), Value: aws.String(r.Name)})
	for k, v := range r.Tags {
		in.Tags = append(in.Tags, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	out, err := s.Client.CreateAccessPoint(ctx, in)
	if err != nil {
		return "", err
	}
	return aws.ToString(out.AccessPointId), nil
}

// Describe implements API.
func (s S3Files) Describe(ctx context.Context, id string) (Info, error) {
	out, err := s.Client.GetAccessPoint(ctx, &s3files.GetAccessPointInput{AccessPointId: aws.String(id)})
	var missing *types.ResourceNotFoundException
	if errors.As(err, &missing) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, err
	}
	info := Info{ID: aws.ToString(out.AccessPointId), FileSystemID: aws.ToString(out.FileSystemId),
		Root: "/", Available: out.Status == types.LifeCycleStateAvailable,
		Failed: out.Status == types.LifeCycleStateError || out.Status == types.LifeCycleStateMisconfigured ||
			out.Status == types.LifeCycleStateDeleted || out.Status == types.LifeCycleStateDeleting}
	if out.RootDirectory != nil && out.RootDirectory.Path != nil {
		info.Root = *out.RootDirectory.Path
	}
	if p := out.PosixUser; p != nil {
		info.User = &User{UID: aws.ToInt64(p.Uid), GID: aws.ToInt64(p.Gid)}
	}
	return info, nil
}

// Delete implements API. Deleting an access point deletes no data.
func (s S3Files) Delete(ctx context.Context, id string) error {
	_, err := s.Client.DeleteAccessPoint(ctx, &s3files.DeleteAccessPointInput{AccessPointId: aws.String(id)})
	var missing *types.ResourceNotFoundException
	if errors.As(err, &missing) {
		return nil
	}
	return err
}

// Find implements API.
func (s S3Files) Find(ctx context.Context, fileSystemID, name string) (string, error) {
	pages := s3files.NewListAccessPointsPaginator(s.Client, &s3files.ListAccessPointsInput{FileSystemId: aws.String(fileSystemID)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return "", err
		}
		for _, p := range page.AccessPoints {
			if aws.ToString(p.Name) == name && p.Status != types.LifeCycleStateDeleted && p.Status != types.LifeCycleStateDeleting {
				return aws.ToString(p.AccessPointId), nil
			}
		}
	}
	return "", nil
}

// reason is an AWS error without what differs from one call to the next (request IDs): a status
// that changed on every failure would call the controller again at once, without backoff.
func reason(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode() + ": " + api.ErrorMessage()
	}
	return "the request to AWS failed; see the controller's log"
}
