# syntax=docker/dockerfile:1

FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/go-service .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/go-service /go-service
EXPOSE 8080
ENTRYPOINT ["/go-service"]
