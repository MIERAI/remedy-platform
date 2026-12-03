# remedy image: the CLI + product rules + the Ollama model command. git is needed by the localgit / github forges,
# python3 by eval/ollama-model.py (ai.command in the example configs).
# docker build -f deploy/Dockerfile -t remedy:dev .
FROM mirror.gcr.io/library/golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/ ./cmd/...

FROM mirror.gcr.io/library/alpine:3.22
RUN apk add --no-cache git ca-certificates python3 && adduser -D -u 65532 remedy
COPY --from=build /out/ /usr/local/bin/
COPY rules /app/rules
COPY eval/ollama-model.py /app/eval/ollama-model.py
USER 65532
ENTRYPOINT ["remedy"]
