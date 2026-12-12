# Tundra

Tundra 讓 Kubernetes 使用者透過 `NFSExport`，將同一個 namespace 裡的既有 PVC 分享為 NFSv3。每個 export 會有專屬的 ArcticWolf Pod、穩定的 Service 位址和用來簽署 NFS file handle 的 Secret。

## 用 Helm 安裝

在 Tundra 專案根目錄執行。準備 Helm 3、能安裝 CRD 和 ClusterRole 的 kubeconfig，以及節點可以拉取的兩個 image。每個叢集安裝一個 controller release，它會監看所有 namespace。

```sh
helm upgrade --install tundra ./charts/tundra \
  --namespace tundra-system --create-namespace \
  --set-string controller.image="$CONTROLLER_IMAGE" \
  --set-string exporter.image="$ARCTICWOLF_IMAGE" \
  --wait --timeout 3m
kubectl -n tundra-system get deployment tundra
```

`CONTROLLER_IMAGE` 與 `ARCTICWOLF_IMAGE` 是完整的 image reference。若要自行建置，請先執行下列步驟，再執行上面的 Helm 指令。預設值 `tundra-controller:v0.1.0` 和 `arcticwolf:a3d078d` 也可用於已預載這兩個 tag 的測試叢集。

### 準備 images

把 `IMAGE_REPO` 換成自己的 registry 路徑。從本專案的 Dockerfile 建置 controller。ArcticWolf 使用上游的 Earthly image target，請選擇與叢集節點相同的架構。

```sh
export IMAGE_REPO=registry.example.com/storage
export CONTROLLER_IMAGE="$IMAGE_REPO/tundra-controller:v0.1.0"
export ARCTICWOLF_IMAGE="$IMAGE_REPO/arcticwolf:a3d078d"

docker build -t "$CONTROLLER_IMAGE" .
docker push "$CONTROLLER_IMAGE"

git clone https://github.com/polrstorage/arcticwolf /tmp/arcticwolf-build
git -C /tmp/arcticwolf-build checkout a3d078d43bfa40c896fb5fc602f3140a1df58771
make -C /tmp/arcticwolf-build image IMAGE_REPO="$IMAGE_REPO" IMAGE_TAG=a3d078d
docker push "$ARCTICWOLF_IMAGE"
```

私有 registry 的 controller pull secret 可在 Helm values 設定 `controller.imagePullSecrets: [{name: regcred}]`。Exporter Pod 在來源 PVC 的 namespace 執行，請在該 namespace 的 default ServiceAccount 設定 pull secret。

## 分享既有 PVC

來源 PVC 需使用支援 Linux kernel file handles 的檔案系統，例如 ext4 或 XFS。Exporter 的 namespace 需允許它以 root 執行並使用 `DAC_READ_SEARCH`。已掛載的 RWO PVC 要能在同一個 node 供 exporter 使用。RWOP PVC 則需先由原本的使用者釋放。

指定已有資料的 PVC。這個範例會建立名為 `reports` 的 export，使用唯讀、root squash 和 ClusterIP。

```sh
NS=analytics
CLAIM=reports-data
kubectl -n "$NS" get pvc "$CLAIM"
sed "s/claimName: reports-data/claimName: $CLAIM/" config/samples/storage_v1alpha1_nfsexport.yaml |
  kubectl -n "$NS" create -f -
kubectl -n "$NS" wait --for=condition=Ready nfsexport/reports --timeout=3m
kubectl -n "$NS" get nfsexport reports -o jsonpath='{.status.endpoint}{"\n"}'
```

在能連到 ClusterIP 的 Linux client 上，用剛取得的 `server` 位址掛載。請先安裝 `nfs-utils` 或 `nfs-common`。ArcticWolf 的 `nolock` 提供同一個 client 內的本機鎖。

```sh
SERVER='10.96.0.10'  # 換成 status.endpoint.server
sudo mkdir -p /mnt/nfsexport-test
sudo mount -t nfs -o ro,nfsvers=3,tcp,nolock "$SERVER:/reports" /mnt/nfsexport-test
ls /mnt/nfsexport-test
```

若要驗證 file handle 可跨 Pod 重建，先讀一個既有檔案，再於管理端執行下列指令。等 rollout 完成後，從原本的 mount 再讀一次並比對內容。

```sh
ID=$(kubectl -n "$NS" get nfsexport reports -o jsonpath='{.metadata.uid}')
kubectl -n "$NS" rollout restart "deployment/nfs-$ID"
kubectl -n "$NS" rollout status "deployment/nfs-$ID"
```

## 升級與解除安裝

Helm 首次安裝會建立 chart 的 CRD。若新版變更 CRD schema，請先從新版 chart 套用 CRD，再執行 `helm upgrade` 並帶入該版的 image 設定。

```sh
kubectl apply --server-side -f charts/tundra/crds/
```

解除安裝 controller 時，Helm 會保留 CRD、現有的 NFSExport 和 exporter。若也要停止分享，先在 client 執行 `sudo umount /mnt/nfsexport-test`，再刪除對應的 NFSExport。來源 PVC 的生命週期獨立於 release。

```sh
kubectl -n "$NS" delete nfsexport reports
kubectl -n "$NS" get pvc "$CLAIM"
helm uninstall tundra -n tundra-system
```

## API 與維運

- `spec.source.persistentVolumeClaim.claimName` 和 `spec.exportPath` 建立後固定。PVC 等待 first consumer 時，controller 會先建立 exporter 讓排程繼續。來源消失、終止或換了 UID，controller 會停止 exporter。
- `spec.readOnly` 預設 true，同時套用到 server 和 Pod mount。`spec.squash` 支援 root（預設）和 all。改為可寫後，檔案系統原本的 POSIX 權限仍會套用，controller 不會替資料改權限。更新設定會重啟該 export。
- `spec.service.type` 預設 ClusterIP，可設為 LoadBalancer。外部 client 使用 status 的 ingress IP 或 hostname。使用 LoadBalancer 時請以 `spec.service.loadBalancerSourceRanges` 設定受信任的 CIDR，並確認 provider 支援這個欄位。防火牆需允許 TCP 111、20048、2049。建立 NFSExport 的權限應只授予可分享該 namespace 資料的人。
- `status.conditions[Ready]` 反映目前 generation 的 exporter、Service endpoint 和位址。卡在 ExporterPending 時，請用 `kubectl -n "$NS" describe pod -l "storage.polr.io/export-uid=$ID"` 看排程或 attach 事件，並檢查 exporter log。
- Signing Secret 的名稱為 `nfs-<NFSExport UID>`。備份時保留原 key 及對應 export 身分。若 key 遺失，controller 會報 HandleKeyLost 並停止 exporter。需還原同一份 key 和正確的 owner reference，或重建 NFSExport 並讓 client 重新 mount。
- PVC 由名稱掛進 Pod。若打算刪除再重建同名 claim，應先卸載、刪除 export 並等待舊 Pod 終止。控制器離線時 Kubernetes 不會替它檢查新 PVC 的 UID。

## 開發驗證

使用 Go 1.24 與 Kubebuilder v4。若修改 API 或 RBAC markers，請執行 `make generate manifests` 並一起提交更新的 chart 檔案。`make test` 使用 Kubernetes 1.33 envtest。

```sh
make generate manifests build test
helm lint --strict charts/tundra
helm template tundra charts/tundra --namespace tundra-system --include-crds
```

### PR 驗證

GitHub Actions 會在 PR、推送到 main 和手動執行時驗證 controller、生成檔案、Helm chart 和單節點 NFSv3。PR 另檢查每筆非 merge commit 的 `type(scope): subject`、正文與作者 DCO sign-off，正文達 100 字元時提示縮短。

在 Linux amd64 可使用與 CI 相同的工具版本。

```sh
ci/install-tool.sh golangci-lint
ci/install-tool.sh helm
ci/install-tool.sh kubeconform
make lint
PATH="$PWD/bin:$PATH" ci/check-chart.sh
```

### Linux NFS 端到端測試

使用全新的 Ubuntu 24.04 amd64 測試 VM。測試帳號需要 Docker、Go、make、Git、無密碼 sudo 與上面的 Helm 安裝。VM 需支援 loop device、ext4 及核心 NFSv3 client。下列指令會安裝 k3s 和系統套件，並掛載測試磁碟。測試結束後請銷毀 VM。

```sh
ci/setup-k3s.sh
PATH="$PWD/bin:$PATH" KUBECONFIG="$PWD/bin/kubeconfig" make test-e2e
```

每次執行會取得 `ghcr.io/polrstorage/arcticwolf:head` 的 digest 並記錄在 `bin/e2e-logs/image.txt`。整輪測試使用這個 digest 和當前 checkout 建置的 controller。失敗時可在 GitHub Actions 下載 `e2e-nfs` artifact，查看 NFSExport 狀態、事件及 Pod logs。

| 案例 | 驗收條件 |
|---|---|
| E01–E04 | 先由 Pod 寫入 PVC，再從 Linux client 掛載、比對 checksum，並驗證唯讀 export 拒絕寫入。 |
| E05–E08 | 更新讀寫設定，檢查 root 和 all squash 的 UID 映射，以及兩個 PVC 的資料隔離。 |
| E09–E10 | 重建 exporter 與 manager 後，以同一個開啟的 file descriptor 做 direct I/O。 |
| E11–E13 | 刪除 export 後回收子資源，確認來源 PVC 的 UID 與內容，並驗證卸載 Helm 後仍保留 CRD、另一份 export 和原始資料。 |
