// Minimal CPA ABI 1 host. Use an independent declaration to catch layout drift.
#include <stdio.h>
#include <stdint.h>
#include <string.h>
#ifdef _WIN32
#include <windows.h>
#else
#include <dlfcn.h>
#endif

typedef struct { void *ptr; size_t len; } buffer;
typedef struct {
    uint32_t version;
    void *context;
    int (*call)(void *, const char *, const uint8_t *, size_t, buffer *);
    void (*release)(void *, size_t);
} host_api;
typedef struct {
    uint32_t version;
    int (*call)(const char *, const uint8_t *, size_t, buffer *);
    void (*release)(void *, size_t);
    void (*shutdown)(void);
} plugin_api;
typedef int (*initialize)(const host_api *, plugin_api *);

int main(int argc, char **argv) {
    if (argc != 2) return 1;
#ifdef _WIN32
    HMODULE lib = LoadLibraryA(argv[1]);
    if (!lib) return 2;
    initialize init = (initialize)GetProcAddress(lib, "cliproxy_plugin_init");
#else
    void *lib = dlopen(argv[1], RTLD_NOW | RTLD_LOCAL);
    if (!lib) { fprintf(stderr, "%s\n", dlerror()); return 2; }
    initialize init = (initialize)dlsym(lib, "cliproxy_plugin_init");
#endif
    if (!init) return 3;
    host_api host = {0};
    plugin_api plugin = {0};
    if (init(&host, &plugin) == 0) return 4;
    host.version = 1;
    if (init(&host, &plugin) != 0 || plugin.version != 1 ||
        !plugin.call || !plugin.release || !plugin.shutdown) return 5;

    char line[16384];
    while (fgets(line, sizeof(line), stdin)) {
        char *payload = strchr(line, '\t');
        if (!payload) return 6;
        *payload++ = 0;
        payload[strcspn(payload, "\r\n")] = 0;
        buffer response = {0};
        int status = plugin.call(line, (const uint8_t *)payload, strlen(payload), &response);
        if (response.ptr && response.len) {
            fwrite(response.ptr, 1, response.len, stdout);
            fputc('\n', stdout);
            fflush(stdout);
        }
        if (response.ptr) plugin.release(response.ptr, response.len);
        if (status != 0 || !response.len) return 7;
    }
    plugin.shutdown();
#ifdef _WIN32
    if (!FreeLibrary(lib)) return 8;
#else
    if (dlclose(lib) != 0) return 8;
#endif
    return 0;
}
