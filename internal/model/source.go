package model

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"strings"

	operatorv1alpha1 "github.com/stokaro/ptah-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	consolev1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/v1"
)

// schemaSource is the schema's source as its spec names it and as its last
// resolution recorded it. The kind comes from the spec: a status written for
// an earlier kind of source leaves resolved empty until the new one is read.
func schemaSource(schema *operatorv1alpha1.PtahSchema) *consolev1.Source {
	spec, status := schema.Spec.Desired, schema.Status.Source
	out := &consolev1.Source{ResolvedAt: timestamp(status.ResolvedAt), Policy: sourcePolicy(spec, status.SourcePolicy)}
	out.Failure = schemaSourceFailure(index(schema.Status.Conditions))
	switch {
	case spec.ConfigMap != nil:
		out.Kind, out.Requested = consolev1.SourceKind_SOURCE_KIND_CONFIG_MAP, spec.ConfigMap.Name
		if revision := status.ConfigMap; revision != nil {
			out.ConfigMapUid, out.ConfigMapResourceVersion = string(revision.UID), revision.ResourceVersion
		}
		if snapshot := status.Snapshot; snapshot != nil {
			out.Resolved, out.ContentDigest, out.SchemaFile = snapshot.Name, snapshot.ContentDigest, snapshot.SchemaFile
			bindResolved(out, out.ConfigMapUid, status.SourcePolicy)
		}
	case spec.Git != nil:
		out.Kind, out.Requested, out.Ref, out.Path = consolev1.SourceKind_SOURCE_KIND_GIT, sourceAddress(spec.Git.URL), gitRef(spec.Git.Ref), spec.Git.Path
		if git := status.Git; git != nil {
			out.Resolved, out.ContentDigest = git.Commit, git.ContentDigest
			bindResolved(out, sourceRevision(git.URL, git.Path), status.SourcePolicy)
		}
	case spec.HTTPS != nil:
		httpsSource(out, spec.HTTPS)
		if download := status.HTTPS; download != nil {
			out.Resolved, out.ContentDigest = download.Digest, download.ContentDigest
			bindResolved(out, sourceRevision(download.URL, download.Path), status.SourcePolicy)
		}
	case spec.S3 != nil:
		s3Source(out, spec.S3)
		if object := status.S3; object != nil {
			out.Resolved, out.ContentDigest, out.ResolvedVersion = object.Digest, object.ContentDigest, object.VersionID
			bindResolved(out, sourceRevision(strings.TrimPrefix(object.Endpoint, "https://"), object.Bucket, object.Key, object.Path), status.SourcePolicy)
		}
	default:
		out.Kind, out.SpecReference = consolev1.SourceKind_SOURCE_KIND_OCI, sourceAddress(spec.OCIRef)
		out.Requested = sourceAddress(firstOf(status.RequestedReference, spec.OCIRef))
		out.Resolved, out.Digest, out.Verified = sourceAddress(status.ResolvedReference), status.Digest, status.Verified
		out.VerifiedAt = timestamp(status.VerifiedAt)
	}
	return out
}

// migrationSource is the same for a migration, whose resolution is the
// artifact binding every later operation reads.
func migrationSource(migration *operatorv1alpha1.PtahMigration, c conditions) *consolev1.Source {
	status := migration.Status
	spec, artifact := migration.Spec.Artifact, status.Artifact
	out := &consolev1.Source{Policy: sourcePolicy(spec, status.SourcePolicy)}
	out.Failure = migrationSourceFailure(status.ActiveOperation, c)
	switch {
	case spec.ConfigMap != nil:
		out.Kind, out.Requested = consolev1.SourceKind_SOURCE_KIND_CONFIG_MAP, spec.ConfigMap.Name
		if revision := status.ConfigMap; revision != nil {
			out.ConfigMapUid, out.ConfigMapResourceVersion = string(revision.UID), revision.ResourceVersion
		}
		if artifact != nil && artifact.Snapshot != nil {
			out.Resolved, out.ContentDigest = artifact.Snapshot.Name, artifact.Snapshot.ContentDigest
			bindResolved(out, out.ConfigMapUid, status.SourcePolicy)
		}
	case spec.Git != nil:
		out.Kind, out.Requested, out.Ref, out.Path = consolev1.SourceKind_SOURCE_KIND_GIT, sourceAddress(spec.Git.URL), gitRef(spec.Git.Ref), spec.Git.Path
		if artifact != nil && artifact.Git != nil {
			out.Resolved, out.ContentDigest = artifact.Git.Commit, artifact.Git.ContentDigest
			bindResolved(out, sourceRevision(artifact.Git.URL, artifact.Git.Path), status.SourcePolicy)
		}
	case spec.HTTPS != nil:
		httpsSource(out, spec.HTTPS)
		if artifact != nil && artifact.HTTPS != nil {
			out.Resolved, out.ContentDigest = artifact.HTTPS.Digest, artifact.HTTPS.ContentDigest
			bindResolved(out, sourceRevision(artifact.HTTPS.URL, artifact.HTTPS.Path), status.SourcePolicy)
		}
	case spec.S3 != nil:
		s3Source(out, spec.S3)
		if artifact != nil && artifact.S3 != nil {
			out.Resolved, out.ContentDigest, out.ResolvedVersion = artifact.S3.Digest, artifact.S3.ContentDigest, artifact.S3.VersionID
			bindResolved(out, sourceRevision(strings.TrimPrefix(artifact.S3.Endpoint, "https://"), artifact.S3.Bucket, artifact.S3.Key, artifact.S3.Path), status.SourcePolicy)
		}
	default:
		out.Kind = consolev1.SourceKind_SOURCE_KIND_OCI
		out.Requested = sourceAddress(spec.OCIRef)
		out.SpecReference = out.Requested
		if artifact != nil {
			out.Resolved, out.Digest = sourceAddress(artifact.ResolvedReference), artifact.Digest
			out.Verified = c.is(operatorv1alpha1.ConditionArtifactVerified, metav1.ConditionTrue)
		}
	}
	return out
}

// sourceAddress keeps the host and path. Parse failures are kept out of the
// response, since a malformed address can still carry user information.
func sourceAddress(address string) string {
	if address == "" {
		return ""
	}
	// OCI references may omit the scheme. Parse their registry as authority
	// so a tag's colon and a digest's @ keep their meanings in the path.
	scheme, _, hasScheme := strings.Cut(address, "://")
	if !hasScheme || strings.ContainsAny(scheme, "/?#") {
		address = "//" + address
	}
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" || parsed.Opaque != "" {
		return ""
	}
	parsed.User = nil
	parsed.RawQuery, parsed.Fragment, parsed.RawFragment, parsed.ForceQuery = "", "", "", false
	return strings.TrimPrefix(parsed.String(), "//")
}

func displaySourceSpec(spec operatorv1alpha1.SourceSpec) operatorv1alpha1.SourceSpec {
	spec.OCIRef = sourceAddress(spec.OCIRef)
	if spec.Git != nil {
		git := *spec.Git
		git.URL = sourceAddress(git.URL)
		spec.Git = &git
	}
	if spec.HTTPS != nil {
		https := *spec.HTTPS
		https.URL = sourceAddress(https.URL)
		spec.HTTPS = &https
	}
	if spec.S3 != nil {
		s3 := *spec.S3
		s3.Endpoint = sourceAddress(s3.Endpoint)
		spec.S3 = &s3
	}
	return spec
}

// sourceRevision mirrors the operator's GitRevision, HTTPSRevision and
// S3Revision using the resolved address and path, before display redaction.
func sourceRevision(parts ...string) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(strings.Join(parts, "\n"))))
}

func bindResolved(out *consolev1.Source, revision string, policy *operatorv1alpha1.SourcePolicyBinding) {
	if revision == "" || out.ContentDigest == "" {
		return
	}
	out.ResolvedBinding = &consolev1.PlanSource{Kind: out.Kind, Revision: revision, ContentDigest: out.ContentDigest}
	if policy != nil {
		out.ResolvedBinding.PolicyUid, out.ResolvedBinding.PolicyDigest = string(policy.UID), policy.Digest
	}
}

func schemaSourceFailure(c conditions) *consolev1.Condition {
	resolved := c[operatorv1alpha1.ConditionArtifactResolved]
	failure := c[operatorv1alpha1.ConditionReconciliationFailed]
	if failure.Status == metav1.ConditionTrue &&
		((resolved.Status == metav1.ConditionFalse && resolved.Reason == string(operatorv1alpha1.ReasonResolveFailed)) ||
			(resolved.Status == metav1.ConditionUnknown && resolved.Reason == string(operatorv1alpha1.ReasonRefreshFailed)) ||
			sourceStepFailed(failure.Message)) {
		return toConditions([]metav1.Condition{failure})[0]
	}
	return verificationRefusal(c)
}

func migrationSourceFailure(operation *operatorv1alpha1.MigrationOperationStatus, c conditions) *consolev1.Condition {
	progressing := c[operatorv1alpha1.ConditionMigrationProgressing]
	if progressing.Reason == string(operatorv1alpha1.ReasonOperationFailed) &&
		(sourceStepFailed(progressing.Message) || (progressing.Status == metav1.ConditionTrue &&
			operation != nil && operation.Type == operatorv1alpha1.MigrationOperationResolve)) {
		return toConditions([]metav1.Condition{progressing})[0]
	}
	return verificationRefusal(c)
}

func verificationRefusal(c conditions) *consolev1.Condition {
	verified := c[operatorv1alpha1.ConditionArtifactVerified]
	if verified.Status == metav1.ConditionFalse && verified.Reason == string(operatorv1alpha1.ReasonPolicyRefused) {
		return toConditions([]metav1.Condition{verified})[0]
	}
	return nil
}

func sourceStepFailed(message string) bool {
	step, detail, found := strings.Cut(strings.TrimPrefix(message, "the "), " step ")
	if !found || !strings.HasPrefix(message, "the ") {
		return false
	}
	switch step {
	case "validate-source-authority", "fetch-schema", "fetch-migrations", "copy-source-snapshot", "fetch-git-source", "fetch-https-source", "fetch-s3-source":
		return strings.HasPrefix(detail, "refused the source's access, so the run never started: ") ||
			(strings.HasPrefix(detail, "exited ") && strings.HasSuffix(detail, ", so the run never started"))
	default:
		return false
	}
}

// httpsSource is what the spec of an HTTPS source names: the download, the
// digest it is pinned to, and what it selects.
func httpsSource(out *consolev1.Source, spec *operatorv1alpha1.HTTPSSourceSpec) {
	out.Kind, out.Requested, out.Path = consolev1.SourceKind_SOURCE_KIND_HTTPS, sourceAddress(spec.URL), spec.Path
	out.Format, out.Digest = string(spec.Format), spec.Digest
}

// s3Source is what the spec of an S3 source names: the object as
// s3://bucket/key, the endpoint the request goes to and the region it is
// signed for, the version when the spec names one, the digest the object is
// pinned to, and what it selects.
func s3Source(out *consolev1.Source, spec *operatorv1alpha1.S3SourceSpec) {
	out.Kind, out.Requested, out.Path = consolev1.SourceKind_SOURCE_KIND_S3, "s3://"+spec.Bucket+"/"+spec.Key, spec.Path
	out.Endpoint, out.Region, out.Ref = sourceAddress(spec.Endpoint), spec.Region, spec.VersionID
	out.Format, out.Digest = string(spec.Format), spec.Digest
}

// unverifiedSource reports a source with no verification policy: a ConfigMap,
// a Git repository, an HTTPS download or an S3 object. The operator writes no
// ArtifactVerified for one, so its resolution is the whole of the Resolve
// stage.
func unverifiedSource(source *consolev1.Source) bool {
	switch source.GetKind() {
	case consolev1.SourceKind_SOURCE_KIND_CONFIG_MAP, consolev1.SourceKind_SOURCE_KIND_GIT,
		consolev1.SourceKind_SOURCE_KIND_HTTPS, consolev1.SourceKind_SOURCE_KIND_S3:
		return true
	default:
		return false
	}
}

// resolvedDetail is what a source without verification resolved to, for the
// Resolve stage.
func resolvedDetail(source *consolev1.Source) string {
	switch {
	case source.GetResolved() == "":
		return ""
	case source.GetKind() == consolev1.SourceKind_SOURCE_KIND_GIT:
		return "commit " + shortCommit(source.GetResolved())
	case source.GetKind() == consolev1.SourceKind_SOURCE_KIND_HTTPS:
		return "download " + shortDigest(source.GetResolved())
	case source.GetKind() == consolev1.SourceKind_SOURCE_KIND_S3:
		return "object " + shortDigest(source.GetResolved())
	default:
		return "snapshot " + source.GetResolved()
	}
}

func shortCommit(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}

// shortDigest keeps a digest's algorithm and the first twelve characters of
// its value, as a commit is shortened.
func shortDigest(digest string) string {
	algorithm, value, found := strings.Cut(digest, ":")
	if !found {
		return shortCommit(digest)
	}
	return algorithm + ":" + shortCommit(value)
}

// gitRef is the branch, tag or commit a Git source asks for.
func gitRef(ref operatorv1alpha1.GitRef) string {
	switch {
	case ref.Branch != "":
		return "branch " + ref.Branch
	case ref.Tag != "":
		return "tag " + ref.Tag
	case ref.Commit != "":
		return "commit " + ref.Commit
	default:
		return ""
	}
}

// sourcePolicy is the source policy the spec names and the one the last
// resolution was checked against. Either may be missing: a policy named and
// never yet read, or one recorded before the spec stopped naming it.
func sourcePolicy(spec operatorv1alpha1.SourceSpec, bound *operatorv1alpha1.SourcePolicyBinding) *consolev1.SourcePolicy {
	if spec.SourcePolicyFrom == nil && bound == nil {
		return nil
	}
	out := &consolev1.SourcePolicy{}
	if named := spec.SourcePolicyFrom; named != nil {
		out.Name = named.Name
	}
	if bound != nil {
		out.Uid, out.Digest = string(bound.UID), bound.Digest
	}
	return out
}

// planSource is what a plan computed from a ConfigMap, Git, HTTPS or S3
// source is bound to. A plan computed from an OCI artifact has none.
func planSource(source *operatorv1alpha1.PlanSourceBinding) *consolev1.PlanSource {
	if source == nil {
		return nil
	}
	out := &consolev1.PlanSource{Revision: source.Revision, ContentDigest: source.ContentDigest}
	switch source.Kind {
	case operatorv1alpha1.SourceKindConfigMap:
		out.Kind = consolev1.SourceKind_SOURCE_KIND_CONFIG_MAP
	case operatorv1alpha1.SourceKindGit:
		out.Kind = consolev1.SourceKind_SOURCE_KIND_GIT
	case operatorv1alpha1.SourceKindHTTPS:
		out.Kind = consolev1.SourceKind_SOURCE_KIND_HTTPS
	case operatorv1alpha1.SourceKindS3:
		out.Kind = consolev1.SourceKind_SOURCE_KIND_S3
	}
	if policy := source.Policy; policy != nil {
		out.PolicyUid, out.PolicyDigest = string(policy.UID), policy.Digest
	}
	return out
}
