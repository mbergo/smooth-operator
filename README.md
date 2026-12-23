# Smooth Operator

**Say what you want in plain language. Review the plan. Smooth Operator applies it to your Kubernetes cluster, undoes it if it breaks, and opens a pull request with the Helm chart.**

You create a `ChatSession` with a prompt. The operator reads the cluster and your repository's Git history, asks an LLM for a plan, and writes that plan as a `SmoothAction`. Nothing changes until someone approves it, unless you ask for auto mode and the plan is low risk.

```mermaid
flowchart LR
    U([You]) -->|prompt| CS[ChatSession]
    CS --> CTX[Cluster state +<br/>repository profile]
    CTX --> LLM[LLM plan]
    LLM --> RISK[Policies and risk]
    RISK --> SA[SmoothAction]
    SA -->|approved| EX[Apply and watch rollout]
    EX -->|healthy| OK[Applied]
    EX -->|broken| RB[RolledBack]
    OK --> S3[(Bucket: plan,<br/>result, chart)]
    S3 --> PR[Pull request<br/>with the chart]
```

## What it does

- **Knows what the system is.** It reads up to 200 commits, the README and the dependency files, and builds a short profile: type of system, critical parts, what changes often, what broke before. Every claim must cite a commit or file that exists, or it is dropped. That proves the source exists, not that the claim is right, so read the plan before you approve it.
- **Waits for approval.** `suggest` mode is the default.
- **Rolls back safely.** If a rollout fails, it undoes only what the action changed. If someone else edited the same field in the meantime, their edit stays and the action ends in `Error`.
- **Runs each action once.** If the operator restarts halfway through, the action is marked `Error` and is not run again.
- **Keeps a record.** With a bucket configured, each run stores its plan, manifests and result, plus a Helm chart when it worked. If the bucket is unreachable, the action still runs and a warning event says what was not stored.
- **Proposes the chart in Git.** Each applied chart becomes a branch, and a workflow opens the pull request. Charts that contain a `Secret` are never pushed.

The LLM, the bucket and the pull requests are each optional. Without them the operator still runs actions that you write by hand.

## Quick start

You need Docker, `kubectl`, Go 1.24+ and a local cluster. These steps were tested on the Kubernetes built into Docker Desktop. No API key is needed.

**1. Build and deploy**

```sh
git clone https://github.com/mbergo/smooth-operator.git
cd smooth-operator
make docker-build IMG=smooth-operator:dev
make deploy IMG=smooth-operator:dev
kubectl -n smooth-operator-system rollout status deploy/smooth-operator-controller-manager
```

With kind, also run `kind load docker-image smooth-operator:dev` before `make deploy`. On a remote cluster, use an image name in your registry and run `make docker-push IMG=...` first.

`make deploy` writes the image name into `config/manager/kustomization.yaml`. Run `git checkout config/manager/kustomization.yaml` to undo that.

**2. Create an action**

```sh
kubectl create namespace smooth-demo
kubectl apply -f - <<'EOF'
apiVersion: smoothoperator.io/v1
kind: SmoothAction
metadata:
  name: expose-web
  namespace: smooth-demo
spec:
  chatRef: expose-web
  mode: suggest
  approval:
    required: true
  patches:
  - kind: Service
    yaml: |
      apiVersion: v1
      kind: Service
      metadata:
        name: web
        namespace: smooth-demo
      spec:
        selector: {app: web}
        ports:
        - port: 80
          targetPort: 8080
EOF
```

The action is now `Proposed` and the Service does not exist yet.

**3. Approve it**

```sh
kubectl -n smooth-demo patch smoothaction expose-web --type merge \
  -p '{"spec":{"approval":{"approvedBy":"you@example.com"}}}'
```

**4. See the result**

```sh
kubectl -n smooth-demo get smoothaction expose-web -o jsonpath='{.status.state}{"\n"}'
kubectl -n smooth-demo get service web
kubectl -n smooth-demo get events --field-selector involvedObject.kind=SmoothAction
```

The state is `Applied`, and the events read `Proposed`, `Approved`, `Applied`.

**5. Clean up**

```sh
kubectl delete namespace smooth-demo
make undeploy
```

`make undeploy` also removes the CRDs, and with them every `ChatSession` and `SmoothAction` in the cluster.

## Ask in plain language

Set `OPENAI_API_KEY` (see [Configuration](#configuration)), then create a session:

```yaml
apiVersion: smoothoperator.io/v1
kind: ChatSession
metadata:
  name: scale-web
  namespace: smooth-demo
spec:
  user: you@example.com
  targetNamespace: smooth-demo
  prompt: "Add autoscaling to web, between 2 and 6 replicas"
  metadata:
    gitRepo: https://github.com/your-org/your-app
    gitPath: .
  preferAuto: false
```

When the session is `Completed`, review the plan in the `SmoothAction` named `action-scale-web`, then approve it as in step 3:

```sh
kubectl -n smooth-demo get smoothaction action-scale-web -o yaml
```

Without an API key, the session still completes, but it only reports what it found in the cluster.

> **What leaves your cluster:** the prompt, cluster state, commit messages, file names, the README and dependency files go to the LLM provider. Do not point it at a repository or namespace you cannot share.

### Auto mode

With `preferAuto: true`, a plan runs without approval only if **all** of these are true:

- the LLM rated it low risk, with at least 70% confidence
- no blocking policy failed
- it has 5 manifests or fewer
- the target namespace name does not contain `prod`, `default` or `kube-system`

Otherwise it becomes a normal suggestion.

| Policy (checked on Deployments) | Effect |
|---|---|
| Runs as non-root | Blocks auto mode |
| No privileged containers | Blocks auto mode |
| No `hostPath` volumes | Blocks auto mode |
| Image from a known public registry | Blocks auto mode |
| Resource limits, readiness and liveness probes | Warning |

These checks run when a plan is created from a `ChatSession`. A `SmoothAction` written by hand skips them.

## Action states

| State | Meaning |
|---|---|
| `Proposed` | Waiting for approval |
| `Executing` | Running now |
| `Applied` | Everything applied and the rollout is healthy |
| `RolledBack` | It failed and every change was undone |
| `Error` | It could not run, was interrupted, or could not be fully undone. Read `status.errors` |

An action runs once. If you edit it after it ran, the edit is not executed; create a new action instead. A rollout has 5 minutes to become healthy.

## Configuration

Settings are environment variables on the operator. Keep the values in a Secret:

```sh
kubectl -n smooth-operator-system create secret generic smooth-operator-env \
  --from-env-file=operator.env
kubectl -n smooth-operator-system set env \
  deploy/smooth-operator-controller-manager --from=secret/smooth-operator-env
```

`operator.env` holds one `NAME=value` per line. Do not commit it.

| Variable | Purpose | Default |
|---|---|---|
| `OPENAI_API_KEY` | Turns on LLM plans | off |
| `OPENAI_BASE_URL` | An OpenAI-compatible endpoint | OpenAI |
| `S3_ENDPOINT`, `S3_BUCKET` | Turns on the bucket | off |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | Bucket credentials | |
| `AWS_REGION` | Bucket region | `us-east-1` |
| `REPO_PROFILE_ALLOWED` | Repositories it may read: `host`, `host/owner` or `host/owner/repo`, comma separated | `github.com` |
| `REPO_PROFILE_PRIVATE` | Private github.com repositories it may read with `GITHUB_TOKEN` | none |
| `GITHUB_TOKEN` | Read access for those repositories | |
| `CHARTS_REPO` | SSH URL that receives the charts. Needs the bucket | off |
| `CHARTS_BASE_BRANCH` | Base branch for the charts | `main` |
| `CHARTS_SSH_KEY_FILE`, `CHARTS_KNOWN_HOSTS_FILE` | Deploy key and host keys | |

The model is fixed in the code as `gpt-4-turbo-preview` (`internal/llm/client.go`).

### The bucket

```text
<namespace>/<action>/v1/plan.json
                       /manifests/00-service.yaml
                       /result.json
                       /chart/<action>-0.1.0.tgz
```

Any S3-compatible store that accepts path-style requests should work. It is tested with SeaweedFS.

### Chart pull requests

The operator holds an SSH key that works on one repository, not a GitHub token. A workflow in that repository opens the pull request.

1. Create a charts repository with a `main` branch. Under **Settings → Actions → General**, allow GitHub Actions to create pull requests.
2. Create a key and add it as a deploy key with write access:

   ```sh
   ssh-keygen -t ed25519 -N '' -f charts_key
   gh repo deploy-key add charts_key.pub -R your-org/charts --allow-write
   ssh-keyscan github.com > known_hosts
   ```

   Compare `known_hosts` with [GitHub's published keys](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints).
3. Add `.github/workflows/open-pr.yml` to the charts repository:

   ```yaml
   name: Open chart PR
   on:
     push:
       branches: ["smooth/**"]
   permissions:
     contents: read
     pull-requests: write
   jobs:
     open-pr:
       runs-on: ubuntu-latest
       if: ${{ !github.event.deleted }}
       steps:
         - env:
             GH_TOKEN: ${{ github.token }}
             GH_REPO: ${{ github.repository }}
             BRANCH: ${{ github.ref_name }}
             MESSAGE: ${{ github.event.head_commit.message }}
             BASE: ${{ vars.CHARTS_BASE_BRANCH || 'main' }}
           run: |
             open=$(gh pr list --head "$BRANCH" --base "$BASE" --state open --json number --jq length)
             if [ "$open" != 0 ]; then exit 0; fi
             title=$(printf '%s\n' "$MESSAGE" | head -n 1)
             printf '%s\n' "$MESSAGE" | tail -n +2 > body.md
             gh pr create --head "$BRANCH" --base "$BASE" --title "$title" --body-file body.md
   ```

   If you set `CHARTS_BASE_BRANCH` on the operator, add a repository variable with the same name and value to the charts repository.

4. Give the operator the key. Set `CHARTS_REPO` in this same step, because the operator does not start if it has the URL but no key or no bucket:

   ```sh
   kubectl -n smooth-operator-system create secret generic smooth-operator-charts \
     --from-file=id=charts_key --from-file=known_hosts=known_hosts
   cat > charts-patch.yaml <<'EOF'
   spec:
     template:
       spec:
         containers:
         - name: manager
           env:
           - {name: CHARTS_REPO, value: "git@github.com:your-org/charts.git"}
           - {name: CHARTS_SSH_KEY_FILE, value: /charts/id}
           - {name: CHARTS_KNOWN_HOSTS_FILE, value: /charts/known_hosts}
           volumeMounts:
           - {name: charts, mountPath: /charts, readOnly: true}
         volumes:
         - name: charts
           secret: {secretName: smooth-operator-charts}
   EOF
   kubectl -n smooth-operator-system patch deploy smooth-operator-controller-manager \
     --patch-file charts-patch.yaml
   ```

When a chart is pushed, its branch and commit are in `status.git`. The field stays empty if there was no push: chart pull requests are off, the plan contains a Secret, the chart did not change, or the push is pending or failed. If the push fails, the action stays `Applied`, a `ChartNotProposed` event says why, and the operator tries again with growing pauses, also after a restart. It gives up only if the chart's branch already holds something else or the chart is gone from the bucket. If the operator stops while an action is still running, the action ends in `Error` and no chart is proposed.

## Limits to know before you rely on it

- **Permissions are cluster-wide.** The operator can change Deployments, Services, Ingresses and HorizontalPodAutoscalers in every namespace. Anyone who can create a `SmoothAction` or a `ChatSession` can use that power. With chart pull requests on, they can also open a branch in your charts repository. Restrict who can create them.
- **Other kinds fail.** An action with a ConfigMap, for example, ends in `Error` until you grant the operator that permission.
- **Secrets in a patch are stored as plain text** in the `SmoothAction` and in the bucket. They are kept out of Git, but do not put them in a patch.
- **`approvedBy` is a text field**, not a verified identity. Kubernetes RBAC decides who can edit it.
- **Prometheus and Loki are not connected yet.** Plans use cluster state only, not metrics or logs.
- **The chat UI in `ui/` does not build yet.** Use `kubectl`.
- **The charts repository is cloned into memory.** Keep it small and only for charts; the operator has a 512 MB limit.
- **Real LLM output is untested.** The full flow was tested with a simulated LLM.
- **Upgrading:** apply the new CRDs before the new operator, and wait for running actions to finish.

## Development

```sh
make test                 # unit and controller tests
make lint
make install && make run  # run the operator on your machine against the current cluster
make help                 # everything else
```

| Path | Contents |
|---|---|
| `api/v1` | `ChatSession` and `SmoothAction` types |
| `internal/controller` | The two reconcilers |
| `internal/repoprofile` | Reads Git history and builds the profile |
| `internal/llm` | Prompts and the LLM client |
| `internal/planner`, `internal/policy` | Plan validation, risk and policies |
| `internal/executor` | Apply, rollout watch and rollback |
| `internal/staging`, `internal/chart`, `internal/chartpr` | Bucket, Helm chart and Git push |

`internal/gitops` and `internal/observability` are early code that the operator does not use.

## License

Apache License 2.0, as stated in the source file headers.
