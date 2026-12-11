# Encrypt a storage

Use this guide when the place that holds your backups is not trusted
with the cluster's Secrets and data: a bucket at a provider, an NFS
export that other systems can read, or any storage that someone other
than the cluster administrators can reach. With `spec.encryption` the
storage gateway encrypts every object with [age](https://age-encryption.org)
before it leaves the cluster and decrypts it on reading. The storage
only ever sees ciphertext; the agents and the backup format do not
change. Field details are in
[configuration.md](../configuration.md#backupstorage) and
[deployment.md](../deployment.md#encryption).

## Before you begin

- kbo is installed and you can create Secrets in the operator namespace
  (`kbo-system` here).
- You have the `kbo` binary of the same release on a workstation, for
  `kbo storage keygen` and for reading backups outside the cluster.
- You have a place outside the cluster for the private keys: a password
  manager, a vault, or offline media. **Without an identity no
  encrypted backup can be read, by kbo or anyone else.**
- The examples use an S3 storage named `s3` with the credentials Secret
  `s3-credentials`, as in
  [deployment.md](../deployment.md#s3-compatible-object-storage).

## Key types

`kbo storage keygen` writes a post-quantum hybrid age identity: a
comment with the time, a comment with the public key (`age1pq1…`, about
2 000 characters) and the private key (`AGE-SECRET-KEY-PQ-1…`). It takes
no options and always writes this type.

Classic X25519 keys (`AGE-SECRET-KEY-1…`, public `age1…`) are accepted
as well, for example from `age-keygen`, where a tool that only knows
them must read the backups. All keys of one storage, identities and
recipients, must be of one family. A Secret that mixes them leaves the
storage `Unavailable` with reason `SecretInvalid` and the message
`… age keys: incompatible recipients: can't mix post-quantum and
classic recipients, or the file would be vulnerable to quantum
computers`.

## The Secret

The BackupStorage names a Secret of the operator namespace with two
keys:

| Key | Required | Contents |
|---|---|---|
| `identity` | yes | One or more age identities (private keys), one per line; `#` comments are allowed |
| `recipients` | no | More public keys, one per line |

Every object is encrypted to the public key of every identity and to
every recipient, so any of them can decrypt it. The gateway decrypts
with the identities. Only the gateway pod mounts this Secret; agents
never see it. When the Secret changes, the gateway restarts with the
new keys (the storage is briefly not `Ready`, and backups wait in
`Pending`). While backups or restores use the storage, the restart waits
for them: until then the gateway works with the old keys, and the
storage's condition `GatewayUpToDate` is `False`
([troubleshooting](../troubleshooting.md#a-gateway-update-waits)).

## Turn on encryption

1. Create the working key and an offline recovery key on a
   workstation:

   ```bash
   kbo storage keygen >kbo-age.txt
   kbo storage keygen >kbo-recovery.txt
   grep '^# public key:' kbo-recovery.txt | cut -d' ' -f4 >kbo-recovery.pub
   ```

   Store copies of `kbo-age.txt` and `kbo-recovery.txt` outside the
   cluster. Then move `kbo-recovery.txt` to offline storage and delete
   it from the workstation: only its public key goes into the cluster.

2. Create the Secret:

   ```bash
   kubectl -n kbo-system create secret generic kbo-age \
     --from-file=identity=kbo-age.txt \
     --from-file=recipients=kbo-recovery.pub
   ```

3. Reference it from the BackupStorage. For a new storage:

   ```yaml
   apiVersion: kbo.kubebench.io/v1alpha1
   kind: BackupStorage
   metadata:
     name: s3
   spec:
     prefix: clusters/production
     s3:
       endpoint: https://s3.example.com
       bucket: backups
       credentialsSecretRef:
         name: s3-credentials
     encryption:
       secretRef:
         name: kbo-age
       readUnencrypted: false
   ```

   `readUnencrypted: false` is right for a new, empty storage: an
   object without encryption is then an error, never data.

   For an existing storage that already holds unencrypted backups, add
   only the `secretRef`, so that the older backups stay readable
   (`readUnencrypted` defaults to `true`):

   ```bash
   kubectl patch backupstorage s3 --type merge \
     -p '{"spec":{"encryption":{"secretRef":{"name":"kbo-age"}}}}'
   ```

4. Wait until the storage is ready again and reports encryption:

   ```bash
   kubectl get backupstorage s3 -o wide
   # NAME   TYPE   TARGET                             PHASE   ENCRYPTED   BACKUPS   AGE   MESSAGE
   # s3     S3     s3://backups/clusters/production   Ready   true        12        40d
   ```

5. Take a backup (or wait for the next scheduled one) and check it
   outside the cluster, as in [Verify](#verify).

## Stop reading unencrypted objects

Whoever may write to the storage can put an unencrypted object in place
of an encrypted one, without any key; with `readUnencrypted: true` the
gateway reads it as data. Turn that off once the storage holds only
encrypted backups.

1. Find the backups that are not encrypted. With `--encrypted-only` an
   unencrypted backup shows the reason in the `NOTE` column:

   ```bash
   export AWS_ACCESS_KEY_ID='your-access-key-id' AWS_SECRET_ACCESS_KEY='your-secret-access-key'
   kbo storage list --s3-endpoint https://s3.example.com --s3-bucket backups \
     --prefix clusters/production --age-identity kbo-age.txt --encrypted-only
   # NAME                     PHASE      STARTED               SIZE     KUBERNETES  NOTE
   # nightly-20261208020000   Completed  2026-12-07T23:00:00Z  2.2 MiB  v1.35.0
   # nightly-20261101020000   -          -                     -        -           cannot decrypt the object backups/nightly-20261101020000/kbo-backup.json: the object is not encrypted, and this storage reads only encrypted objects
   ```

2. Let them expire, or delete their Backup objects
   (`kubectl delete backup <name>`). An incremental volume copy made
   after the switch can be based on an unencrypted parent: run
   `kbo storage verify <backup> … --age-identity kbo-age.txt --encrypted-only`
   on the backups you keep, which reads every copy of each chain.

3. Refuse unencrypted objects:

   ```bash
   kubectl patch backupstorage s3 --type merge \
     -p '{"spec":{"encryption":{"readUnencrypted":false}}}'
   ```

From then on reading an unencrypted object fails. A Restore of such a
backup fails with
`… cannot decrypt the object backups/<backup>/manifests/artifact.json:
the object is not encrypted, and this storage reads only encrypted
objects`, and the import scan reports such a backup, when the cluster
has no Backup object for it, in an `ImportFailed` Event on the
BackupStorage.

## Rotate the keys

A new identity is added next to the old one, and the old one is removed
once nothing needs it.

1. Create the new identity:

   ```bash
   kbo storage keygen >kbo-age-2.txt
   ```

2. Put both identities into the Secret, keeping the recovery key:

   ```bash
   cat kbo-age.txt kbo-age-2.txt >kbo-age-both.txt
   kubectl -n kbo-system create secret generic kbo-age \
     --from-file=identity=kbo-age-both.txt \
     --from-file=recipients=kbo-recovery.pub \
     --dry-run=client -o yaml | kubectl apply -f -
   ```

   The gateway restarts, once no backup or restore uses the storage:

   ```bash
   kubectl wait backupstorage <storage> --for=condition=GatewayUpToDate --timeout=6h
   ```

   From then on, new objects are encrypted to both identities and the
   recovery key; older objects still decrypt with the old identity.

3. Wait until every backup made **before** the gateway restarted in
   step 2 is gone: through
   retention, `ttl`, or `kubectl delete backup`
   (`kubectl get backups --sort-by=.status.startTime` lists them by
   age). An incremental copy made after step 2 can be based on an older
   copy that only the old identity opens; retention keeps such a parent
   as long as a kept copy needs it, so this lasts until the chains that
   began before step 2 have been replaced by new full copies and
   pruned.

4. Remove the old identity:

   ```bash
   kubectl -n kbo-system create secret generic kbo-age \
     --from-file=identity=kbo-age-2.txt \
     --from-file=recipients=kbo-recovery.pub \
     --dry-run=client -o yaml | kubectl apply -f -
   ```

5. Check that every backup still in the storage can be read with the
   new identity alone:

   ```bash
   kbo storage list --s3-endpoint https://s3.example.com --s3-bucket backups \
     --prefix clusters/production --age-identity kbo-age-2.txt
   ```

   A backup that only the old identity opens shows
   `identity did not match any of the recipients` in the `NOTE` column.

Objects are never re-encrypted: a key that was compromised can still
read every object encrypted to it. To change the key family (X25519 to
post-quantum), use a new storage or prefix with the new keys and keep a
`readOnly` storage with the old keys for the old backups.

## Read backups outside the cluster

`kbo storage` reads an encrypted storage with the flag
`--age-identity <file>`, an age identity file such as `kbo-age.txt` or
the offline `kbo-recovery.txt`. `--encrypted-only` (only together with
`--age-identity`) refuses objects that are not encrypted, as
`readUnencrypted: false` does in the cluster. The other flags are those
of [configuration.md](../configuration.md#kbo-storage).

```bash
export AWS_ACCESS_KEY_ID='your-access-key-id' AWS_SECRET_ACCESS_KEY='your-secret-access-key'
flags="--s3-endpoint https://s3.example.com --s3-bucket backups --prefix clusters/production"
kbo storage list $flags --age-identity kbo-age.txt
kbo storage show nightly-20261208020000 $flags --age-identity kbo-age.txt
kbo storage verify nightly-20261208020000 $flags --age-identity kbo-age.txt --encrypted-only
kbo storage download nightly-20261208020000 manifests -o manifests.tar $flags --age-identity kbo-age.txt
```

Without kbo, every stored object is an ordinary age file. A chunk
decrypts with the age tool and decompresses with `zstd`; the chunks of
one part, decrypted in order and concatenated, give the whole
compressed file:

```bash
age --decrypt -i kbo-age.txt manifests.tar.zst.00000 | zstd -d | tar tf -
```

An incremental volume copy holds only what changed since its parent;
`kbo storage download` merges the chain into the whole tree.

## What is and is not encrypted

Every object the gateway writes is encrypted: the index of each backup
(`kbo-backup.json`, with the Backup's spec and status, cluster UID,
Kubernetes version and messages), the descriptors (`artifact.json`,
with the checksums), the data chunks, the file indexes and deletion
lists of volume copies, and the reports of restores.

Visible to anyone who can list the storage:

- **Object names.** Below the prefix the layout is
  `backups/<backup>/…` and `restores/<restore>/…`
  ([architecture.md](../architecture.md#storage-layout)), so the names
  of backups (a schedule's name and run time), restores, and the
  namespace and claim of every copied volume
  (`volumes/<namespace>/<claim>/`) are readable. The snapshot's name
  tells an etcd datastore (`snapshot.db.zst`) from a SQLite one
  (`state.db.zst`). The gateway's probe writes and deletes objects
  below `kbo-probe/`.
- **Sizes and times.** An encrypted object is its plaintext plus a
  header of about 1.5 KiB per post-quantum recipient and 16 bytes per
  64 KiB, so its size gives the compressed size of the data; the number
  of chunks and the storage's own timestamps are visible too.
- **The key type and count.** The age header names one stanza per
  recipient (`mlkem768x25519` for post-quantum keys, `X25519` for
  classic ones).

Between the agents and the gateway data travels over TLS; between the
gateway and the storage it is ciphertext. Use an `https://` S3 endpoint
all the same: the requests and their credentials are not age's to
protect.

## Integrity

Encryption keeps the data secret; it does not prove who wrote it. age
authenticates each object for the holders of an identity, but anyone
who knows a recipient (a public key) can make an object that decrypts.
The checksums are stored next to the data, so someone who can write to
the storage and knows a public key can replace a whole backup
consistently, and neither a restore nor `kbo storage verify` notices
([security.md](../security.md#storage-credentials-and-transport)).
A restore applies what the backup holds with `cluster-admin` rights.

- Keep the public keys (`recipients`, the `# public key` comments) with
  the administrators, not next to the storage.
- Set `readUnencrypted: false` once every backup is encrypted.
- Turn on the storage's versioning or object lock where it offers them,
  so that an object that was overwritten or deleted can be brought back
  in the storage itself. kbo does not read older versions, and its own
  deletions (retention, `ttl`) then leave them behind: expire them with
  the storage's lifecycle rules after the time you want to be able to
  recover.
- Give the storage credentials of each cluster access to its own prefix
  only.

## Verify

- `kubectl get backupstorage s3 -o wide` shows `ENCRYPTED` `true` and
  phase `Ready`.
- `kbo storage list … --age-identity kbo-age.txt --encrypted-only`
  lists every backup with its phase and no note.
- `kbo storage verify <backup> … --age-identity kbo-recovery.txt
  --encrypted-only` passes with the offline key: it proves that the
  recovery key works. It ends with `Backup <backup>: all <n> parts
  verified`.
- Without `--age-identity` the same list shows
  `encrypted: pass --age-identity with the key that encrypted it`
  for every encrypted backup: the index is ciphertext.
- A test restore into another namespace completes
  ([deployment.md](../deployment.md#into-another-namespace)).

## Limits and pitfalls

- **Losing every identity loses every encrypted backup.** Keep the
  working identity and a recovery key outside the cluster, and test them
  with `kbo storage verify`. A disaster that takes the cluster also
  takes the Secret.
- `kbo storage keygen` has no options: `kbo storage keygen --help`
  prints a new key, not help.
- The Secret must have the key `identity`; `recipients` alone is
  refused (`SecretInvalid`).
- One key family per storage; see [Key types](#key-types).
- Encryption does not hide object names, sizes, times or the number of
  keys; see [What is and is not encrypted](#what-is-and-is-not-encrypted).
- Rotation never re-encrypts existing objects.
- A storage shared by several clusters with one key: every cluster that
  has the identity reads every backup. Use a key per cluster, or per
  prefix, where that matters.
- A BackupStorage without `encryption` over a prefix of encrypted
  backups is not ready (reason `EncryptionKeyMissing`) as soon as its
  scan finds one it would import: set `spec.encryption` with the key.
- `kubectl explain backupstorage.spec.encryption` still describes X25519
  keys only; post-quantum keys work as described here.

## Related

- [Disaster recovery](disaster-recovery.md): where the keys fit in a
  recovery.
- [Schedules and retention](schedules-and-retention.md): how long old
  backups, and so old keys, stay needed.
- [Monitoring](monitoring.md): `KboStorageUnavailable` after a bad key
  Secret.
- [Troubleshooting](../troubleshooting.md#encryption-keys-are-refused):
  keys that are refused, backups that cannot be read.
- Reference: [BackupStorage](../configuration.md#backupstorage) in
  configuration.md; [encryption](../deployment.md#encryption) in
  deployment.md; [security.md](../security.md);
  [kbo storage](../reference/cli.md#kbo-storage).
