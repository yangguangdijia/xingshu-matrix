// Package k8snativeauth admits single-namespace Kubernetes reads (get and list)
// only when three independent checks all agree:
//
//  1. the product allowlist of namespaced, conventional resources;
//  2. the caller's current platform authority: environment, cluster, namespace
//     and read permission, capped by the permissions of the authenticating token;
//  3. a server-controlled restricted Kubernetes identity. The read itself runs
//     under that identity, so native RBAC decides the actual request.
//
// There is no fallback to the platform's own credential, no decision cache and
// no watch. Missing or unknown state denies the read. Nothing in this package is
// mounted or enabled by default, and it ships no identity mappings.
package k8snativeauth
