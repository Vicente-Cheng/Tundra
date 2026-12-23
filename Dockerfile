FROM golang:1.24@sha256:d2d2bc1c84f7e60d7d2438a3836ae7d0c847f4888464e7ec9ba3a1339a1ee804 AS golang

FROM golang AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
RUN CGO_ENABLED=0 go build -trimpath -o /manager ./cmd

# Keep the runtime shell-free. Only the opt-in agent invokes nft.
FROM golang AS nft
RUN apt-get -o Acquire::Retries=3 update \
    && apt-get install -y --no-install-recommends nftables \
    && mkdir /runtime \
    && ldd /usr/sbin/nft | awk '/=> \// {print $3} $1 ~ /^\// {print $1}' > /libs \
    && cp -L --parents /usr/sbin/nft $(sed 's|^/lib|/usr/lib|' /libs) /runtime/

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=nft /runtime/ /
COPY --from=build /manager /manager
USER 65532:65532
RUN ["/usr/sbin/nft", "--version"]
ENTRYPOINT ["/manager"]
