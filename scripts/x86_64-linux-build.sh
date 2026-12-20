cd src

# libnorn.so, which Carla loads (the API is in api.go)
go build -buildmode=c-shared -o ../build/libnorn.so .
