package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"k8s.io/client-go/rest"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/k8snativeauth"
)

var (
	_ k8snativeauth.ClusterDirectory = NativeReadSources{}
	_ k8snativeauth.TransportSource  = NativeReadSources{}
)

// NativeReadSources exposes this registry to the restricted native-read path.
// Nothing mounts it by default.
type NativeReadSources struct{ m *Module }

// NativeReadSources returns the registry adapter of a registered module.
func (m *Module) NativeReadSources() NativeReadSources { return NativeReadSources{m: m} }

// ClusterRecord implements k8snativeauth.ClusterDirectory.
func (s NativeReadSources) ClusterRecord(ctx context.Context, clusterID int64) (k8snativeauth.ClusterRecord, error) {
	cl, err := s.load(ctx, clusterID)
	if err != nil {
		return k8snativeauth.ClusterRecord{}, err
	}
	return k8snativeauth.ClusterRecord{ID: cl.ID, Env: cl.Env, Generation: clusterGeneration(cl)}, nil
}

// Transport implements k8snativeauth.TransportSource. The returned config still
// carries the platform credential; only the impersonating provider may use it.
func (s NativeReadSources) Transport(ctx context.Context, clusterID int64, generation string) (*rest.Config, error) {
	cl, err := s.load(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	if clusterGeneration(cl) != generation {
		return nil, k8snativeauth.ErrStale
	}
	kc, err := s.m.kube(ctx, cl)
	if err != nil {
		return nil, fmt.Errorf("%w: cluster transport: %w", k8snativeauth.ErrUnavailable, err)
	}
	return rest.CopyConfig(kc.rest), nil
}

func (s NativeReadSources) load(ctx context.Context, clusterID int64) (*Cluster, error) {
	if s.m == nil || s.m.d == nil {
		return nil, fmt.Errorf("%w: cluster module is not registered", k8snativeauth.ErrUnavailable)
	}
	cl, err := s.m.loadCluster(ctx, clusterID)
	if err != nil {
		var he *httpx.Error
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			return nil, fmt.Errorf("%w: unknown cluster", k8snativeauth.ErrDenied)
		}
		return nil, fmt.Errorf("%w: load cluster: %w", k8snativeauth.ErrUnavailable, err)
	}
	return cl, nil
}

// clusterGeneration changes when the registry identity, endpoint, connection
// mode, credential or agent binding change; health checks leave it alone.
func clusterGeneration(cl *Cluster) string {
	h := sha256.New()
	for _, part := range []string{
		strconv.FormatInt(cl.ID, 10), cl.Name, cl.Env, cl.APIServer, cl.ConnectMode,
		cl.UpdatedAt.UTC().Format(time.RFC3339Nano), cl.agentFingerprint, cl.encKubeconfig,
	} {
		fmt.Fprintf(h, "%d:%s|", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}
