package driver

import (
	"context"
	"errors"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// fakeSnapshotDeleter makes deleteLVMSnapshot return err and records the
// snapshot names it was asked to delete.
func fakeSnapshotDeleter(t *testing.T, err error) *[]string {
	t.Helper()
	orig := deleteLVMSnapshot
	t.Cleanup(func() { deleteLVMSnapshot = orig })
	deleted := []string{}
	deleteLVMSnapshot = func(snapName string) error {
		deleted = append(deleted, snapName)
		return err
	}
	return &deleted
}

// TestDeleteSnapshot checks that a snapshot which is already gone is reported
// as success, as the CSI spec requires, while any other failure of the delete
// is still reported to the caller.
func TestDeleteSnapshot(t *testing.T) {
	notFound := k8serror.NewNotFound(
		schema.GroupResource{Group: "local.openebs.io", Resource: "lvmsnapshots"},
		"snapshot-1",
	)

	tests := map[string]struct {
		deleteErr error
		code      codes.Code
	}{
		"snapshot deleted": {
			deleteErr: nil,
			code:      codes.OK,
		},
		"snapshot already gone": {
			deleteErr: notFound,
			code:      codes.OK,
		},
		"delete failed": {
			deleteErr: errors.New("an internal error occurred"),
			code:      codes.Internal,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			deleted := fakeSnapshotDeleter(t, test.deleteErr)
			cs := &controller{volumeLock: newVolumeLock()}

			resp, err := cs.DeleteSnapshot(context.Background(), &csi.DeleteSnapshotRequest{
				SnapshotId: "pvc-1@snapshot-1",
			})

			assert.Equal(t, test.code, status.Code(err), "error: %v", err)
			assert.Equal(t, []string{"snapshot-1"}, *deleted)
			if test.code == codes.OK {
				assert.NotNil(t, resp)
			}
		})
	}
}
