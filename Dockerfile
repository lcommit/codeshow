# codeshow server image, viewer included:
#   docker build -t codeshow .
#   docker run -d -p 7773:7773 -v codeshow-data:/data codeshow
# The first run writes the admin key to /data/initial-key (0600); read it with
#   docker run --rm -v codeshow-data:/data alpine cat /data/initial-key
# then delete that file.
FROM node:22 AS viewer
WORKDIR /src/viewer
COPY viewer/package.json viewer/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY viewer/ ./
RUN node build.mjs /out/dist

FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=viewer /out/dist viewer/dist
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -tags embedviewer \
      -ldflags "-s -w -X github.com/lcommit/codeshow/internal/server.Version=${VERSION}" \
      -o /out/codeshow ./cmd/codeshow
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/codeshow /codeshow
COPY --from=build --chown=65532:65532 /out/data /data
VOLUME /data
EXPOSE 7773
USER nonroot
ENTRYPOINT ["/codeshow", "serve", "--data", "/data", "--listen", "0.0.0.0:7773"]
