FROM golang:1.27 AS build
WORKDIR /src
COPY backend-go/go.mod backend-go/go.sum ./
RUN go mod download
COPY backend-go/cmd ./cmd
COPY backend-go/internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -o /bin/brandbot ./cmd/api && \
    CGO_ENABLED=0 go build -trimpath -o /bin/bootstrap ./cmd/bootstrap && \
    CGO_ENABLED=0 go build -trimpath -o /bin/snapshot ./cmd/snapshot

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates ffmpeg fonts-dejavu-core wget && rm -rf /var/lib/apt/lists/*
WORKDIR /app/backend
COPY --from=build /bin/brandbot /bin/bootstrap /bin/snapshot /usr/local/bin/
RUN mkdir -p uploads backups
ENV HOST=0.0.0.0 PORT=3001 NODE_ENV=production
EXPOSE 3001
CMD ["brandbot"]
