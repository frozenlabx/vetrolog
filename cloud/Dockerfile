# VetroLog Cloud API. Build from the cloud/ directory:
#   docker build -t vetrolog-api .
FROM golang:1.26.12-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/vetrolog-api ./cmd/vetrolog-api

# No shell, no package manager, not root.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/vetrolog-api /vetrolog-api
USER nonroot:nonroot
EXPOSE 8080
CMD ["/vetrolog-api", "serve"]
