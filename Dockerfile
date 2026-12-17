FROM golang:1.27-alpine AS swagger

RUN apk add --no-cache gcc musl-dev sqlite-dev
RUN go install github.com/swaggo/swag/cmd/swag@latest

WORKDIR /build
COPY server/go.mod server/go.sum ./
COPY server/third_party/go-vcard ./third_party/go-vcard
RUN go mod download
COPY server/ .
RUN swag init -g cmd/server/main.go -o docs --parseDependency --parseInternal

FROM oven/bun:1.4-alpine AS frontend
ARG VERSION=dev
ENV VITE_APP_VERSION=${VERSION}

WORKDIR /build/web
COPY web/package.json web/bun.lock ./
# Bun 1.4 rejects the abbreviated --frozen flag.
RUN bun install --frozen-lockfile
COPY web/ .
COPY --from=swagger /build/docs/swagger.json /build/server/docs/swagger.json
RUN bun run gen:api && bun run build

FROM golang:1.27-alpine AS backend
ARG VERSION=dev

RUN apk add --no-cache gcc musl-dev sqlite-dev

WORKDIR /build
COPY server/go.mod server/go.sum ./
COPY server/third_party/go-vcard ./third_party/go-vcard
RUN go mod download
COPY server/ .
COPY --from=swagger /build/docs ./docs/
COPY --from=frontend /build/web/dist ./internal/frontend/dist/

RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o bonds-server cmd/server/main.go

FROM alpine:3.25

# PostgreSQL backup/restore shells out to pg_dump/psql in BackupService.
# Keep the packaged client major aligned with the latest supported server major.
RUN apk add --no-cache \
    ca-certificates \
    postgresql18-client \
    sqlite-libs \
    tzdata
WORKDIR /app
COPY --from=backend /build/bonds-server .
RUN mkdir -p /app/data

EXPOSE 8080
ENV DB_DRIVER=sqlite \
    DB_DSN=/app/data/bonds.db \
    APP_ENV=production

CMD ["./bonds-server"]
