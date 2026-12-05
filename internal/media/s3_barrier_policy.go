package media

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

// S3PrivateBarrierConfig describes one dedicated original-upload namespace.
// Upload and worker role ARNs are distinct. RecoveryRoleARN opts into the
// managed signature recovery variant and must name a third broker-only role.
type S3PrivateBarrierConfig struct {
	Bucket                string
	TenantID              uuid.UUID
	UploadRoleARN         string
	WorkerRoleARN         string
	RecoveryRoleARN       string
	RecoveryWritersFenced bool
	SealKey               []byte
}

var barrierRoleARN = regexp.MustCompile(`^arn:(aws|aws-cn|aws-us-gov):iam::([0-9]{12}):role/[A-Za-z0-9_+=,.@/-]{1,512}$`)

// S3PrivateBarrierBucketPolicy returns the exact deny policy the barrier
// requires. Deploy it on a dedicated bucket with separately scoped role
// grants. The generated policy grants no permissions itself.
func S3PrivateBarrierBucketPolicy(cfg S3PrivateBarrierConfig) ([]byte, error) {
	upload, worker := barrierRoleARN.FindStringSubmatch(cfg.UploadRoleARN), barrierRoleARN.FindStringSubmatch(cfg.WorkerRoleARN)
	if !validBucket(cfg.Bucket) || cfg.TenantID == uuid.Nil || len(upload) == 0 || len(worker) == 0 ||
		upload[1] != worker[1] || cfg.UploadRoleARN == cfg.WorkerRoleARN || cfg.RecoveryWritersFenced && cfg.RecoveryRoleARN == "" {
		return nil, ErrInvalidRequest
	}
	// Block every alternate path on the dedicated bucket, including S3
	// replication and unversioned deletes that would displace a barrier.
	resource := "arn:" + upload[1] + ":s3:::" + cfg.Bucket + "/*"
	statement := func(sid string, actions []string, condition map[string]any) map[string]any {
		value := map[string]any{"Sid": sid, "Effect": "Deny", "Principal": "*", "Action": actions, "Resource": resource}
		if condition != nil {
			value["Condition"] = condition
		}
		return value
	}
	roles := []string{cfg.UploadRoleARN, cfg.WorkerRoleARN}
	var deletionRoles any = cfg.WorkerRoleARN
	if cfg.RecoveryRoleARN != "" {
		recovery := barrierRoleARN.FindStringSubmatch(cfg.RecoveryRoleARN)
		if len(recovery) == 0 || recovery[1] != upload[1] || recovery[2] != upload[2] || recovery[2] != worker[2] ||
			cfg.RecoveryRoleARN == cfg.UploadRoleARN || cfg.RecoveryRoleARN == cfg.WorkerRoleARN {
			return nil, ErrInvalidRequest
		}
		roles = append(roles, cfg.RecoveryRoleARN)
		deletionRoles = []string{cfg.WorkerRoleARN, cfg.RecoveryRoleARN}
	}
	statements := []any{
		statement("DenyAlternateWriters", []string{"s3:PutObject"}, map[string]any{
			"ArnNotEquals": map[string]any{"aws:PrincipalArn": roles},
		}),
		statement("RequireCreateOnlyUpload", []string{"s3:PutObject"}, map[string]any{
			"ArnEquals":               map[string]any{"aws:PrincipalArn": cfg.UploadRoleARN},
			"StringNotEqualsIfExists": map[string]any{"s3:if-none-match": "*"},
		}),
		statement("RequireConditionalWorkerWrite", []string{"s3:PutObject"}, map[string]any{
			"ArnEquals": map[string]any{"aws:PrincipalArn": cfg.WorkerRoleARN},
			"Null":      map[string]any{"s3:if-none-match": "true", "s3:if-match": "true"},
		}),
		statement("DenyCopyIntoOriginals", []string{"s3:PutObject"}, map[string]any{
			"Null": map[string]any{"s3:x-amz-copy-source": "false"},
		}),
		statement("DenyBarrierDisplacementAndReplication", []string{
			"s3:DeleteObject", "s3:ReplicateObject", "s3:ReplicateDelete", "s3:BypassGovernanceRetention",
		}, nil),
		statement("DenyAlternateVersionDeletion", []string{"s3:DeleteObjectVersion"}, map[string]any{
			"ArnNotEquals": map[string]any{"aws:PrincipalArn": deletionRoles},
		}),
	}
	if cfg.RecoveryRoleARN != "" {
		statements = append(statements,
			statement("RequireCurrentETagForRecovery", []string{"s3:PutObject"}, map[string]any{
				"ArnEquals": map[string]any{"aws:PrincipalArn": cfg.RecoveryRoleARN},
				"Null":      map[string]any{"s3:if-match": "true"},
			}),
			statement("DenyCreateOnlyRecovery", []string{"s3:PutObject"}, map[string]any{
				"ArnEquals": map[string]any{"aws:PrincipalArn": cfg.RecoveryRoleARN},
				"Null":      map[string]any{"s3:if-none-match": "false"},
			}),
			statement("DenyRecoveryProtectionChanges", []string{"s3:PutObjectRetention", "s3:PutObjectLegalHold"}, map[string]any{
				"ArnEquals": map[string]any{"aws:PrincipalArn": cfg.RecoveryRoleARN},
			}))
	}
	if cfg.RecoveryWritersFenced {
		statements = append(statements, statement("DenyOrdinaryWritersDuringRecovery", []string{"s3:PutObject", "s3:DeleteObjectVersion"}, map[string]any{
			"ArnNotEquals": map[string]any{"aws:PrincipalArn": cfg.RecoveryRoleARN},
		}))
	}
	return json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
}

type s3BarrierPolicyReader interface {
	s3LifecycleReader
	GetBucketPolicy(context.Context, *s3.GetBucketPolicyInput, ...func(*s3.Options)) (*s3.GetBucketPolicyOutput, error)
	GetBucketReplication(context.Context, *s3.GetBucketReplicationInput, ...func(*s3.Options)) (*s3.GetBucketReplicationOutput, error)
}

func (purger *S3PrivateBarrierPurger) verifyNamespace(ctx context.Context) error {
	client, ok := purger.store.client.(s3BarrierPolicyReader)
	if !ok {
		return ErrPrivateUploadWriteFenceRequired
	}
	bucket := aws.String(purger.store.bucket)
	current, err := client.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: bucket}, purgeNoRetry)
	if err != nil || current == nil || !sameBarrierPolicy(aws.ToString(current.Policy), purger.policy) {
		return ErrPrivateUploadWriteFenceRequired
	}
	if privateLifecycleExpiration(ctx, client, bucket, "tenants/"+purger.tenant.String()+"/owners/") != "NO_OVERLAP" {
		return ErrPrivateUploadWriteFenceRequired
	}
	if _, err := client.GetBucketReplication(ctx, &s3.GetBucketReplicationInput{Bucket: bucket}, purgeNoRetry); purgeProviderCode(err) != "ReplicationConfigurationNotFoundError" {
		return ErrPrivateUploadWriteFenceRequired
	}
	return nil
}

func sameBarrierPolicy(actual string, expected []byte) bool {
	if len(actual) == 0 || len(actual) > 20<<10 {
		return false
	}
	var compact bytes.Buffer
	return json.Compact(&compact, []byte(actual)) == nil && bytes.Equal(compact.Bytes(), expected)
}
