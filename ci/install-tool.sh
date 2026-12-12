#!/usr/bin/env bash
# Install verified Linux amd64 binaries for the GitHub runner.
set -euo pipefail
case "$1" in
  golangci-lint)
    url=https://github.com/golangci/golangci-lint/releases/download/v2.5.0/golangci-lint-2.5.0-linux-amd64.tar.gz
    sha=c77313a77e19b06123962c411d9943cc0d092bbec76b956104d18964e274902e
    member=golangci-lint-2.5.0-linux-amd64/golangci-lint
    ;;
  kind)
    url=https://github.com/kubernetes-sigs/kind/releases/download/v0.33.0/kind-linux-amd64
    sha=aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d
    member=
    ;;
  helm)
    url=https://get.helm.sh/helm-v3.18.6-linux-amd64.tar.gz
    sha=3f43c0aa57243852dd542493a0f54f1396c0bc8ec7296bbb2c01e802010819ce
    member=linux-amd64/helm
    ;;
  kubeconform)
    url=https://github.com/yannh/kubeconform/releases/download/v0.7.0/kubeconform-linux-amd64.tar.gz
    sha=c31518ddd122663b3f3aa874cfe8178cb0988de944f29c74a0b9260920d115d3
    member=kubeconform
    ;;
  *) exit 2 ;;
esac
archive=$(mktemp)
trap 'rm -f "$archive"' EXIT
curl -fsSL --retry 3 "$url" -o "$archive"
echo "$sha  $archive" | sha256sum -c -
mkdir -p bin
if [[ -n "$member" ]]; then
  tar -xOzf "$archive" "$member" > "bin/$1"
else
  cp "$archive" "bin/$1"
fi
chmod +x "bin/$1"
