# The public demo: the Go service and PostgreSQL in one container.
#
# Normally the database would be a separate service. Here its data is erased at
# every start anyway, and one container can run on any free host, with no
# database account and no free database that expires.
#
# Build from the repository root: docker build -f deploy/demo/Dockerfile .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /demo ./cmd/demo

FROM postgres:16-alpine
COPY --from=build /demo /usr/local/bin/demo
COPY deploy/demo/start.sh /usr/local/bin/start.sh
# PostgreSQL listens inside the container only, so it needs no password.
ENV POSTGRES_HOST_AUTH_METHOD=trust \
    DATABASE_URL="postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable&pool_max_conns=10" \
    PORT=8080
USER postgres
EXPOSE 8080
ENTRYPOINT ["sh", "/usr/local/bin/start.sh"]
