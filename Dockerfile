# Build stage: compile a static binary.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go pages.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /orchestrator .

# Final image: nothing but the binary. No shell, no package manager.
FROM scratch
COPY --from=build /orchestrator /orchestrator
EXPOSE 8080 8081
ENTRYPOINT ["/orchestrator"]
