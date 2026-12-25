// Linux bridge to the system libcurl. Resolve on first network use so
// offline replays and cache hits don't load libcurl and its TLS libraries.
#include <curl/curl.h>
#include <dlfcn.h>
#include <pthread.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

static pthread_once_t once = PTHREAD_ONCE_INIT;
static CURL *(*make_easy)(void);
static CURLcode (*option)(CURL *, CURLoption, ...);
static CURLcode (*perform)(CURL *);
static CURLcode (*info)(CURL *, CURLINFO, ...);
static void (*cleanup)(CURL *);
static struct curl_slist *(*append)(struct curl_slist *, const char *);
static void (*free_list)(struct curl_slist *);
static int ready;

static void load_curl(void) {
    void *lib = dlopen("libcurl.so.4", RTLD_NOW | RTLD_LOCAL);
    if (!lib) return;
    CURLcode (*init)(long) = dlsym(lib, "curl_global_init");
    make_easy = dlsym(lib, "curl_easy_init");
    option = dlsym(lib, "curl_easy_setopt");
    perform = dlsym(lib, "curl_easy_perform");
    info = dlsym(lib, "curl_easy_getinfo");
    cleanup = dlsym(lib, "curl_easy_cleanup");
    append = dlsym(lib, "curl_slist_append");
    free_list = dlsym(lib, "curl_slist_free_all");
    ready = init && make_easy && option && perform && info && cleanup &&
        append && free_list && init(CURL_GLOBAL_DEFAULT) == CURLE_OK;
}

struct output { unsigned char *data; size_t capacity, used; };
static size_t receive(char *ptr, size_t width, size_t count, void *context) {
    struct output *out = context;
    if (width && count > (out->capacity - out->used) / width) return 0;
    size_t n = width * count;
    if (n) memcpy(out->data + out->used, ptr, n);
    out->used += n;
    return n;
}

// Failures of the connection rather than of the request: worth another try.
// Certificate errors, bad URLs and oversized replies are not among them.
static int dropped(CURLcode rc) {
    switch (rc) {
    case CURLE_COULDNT_RESOLVE_HOST: case CURLE_COULDNT_CONNECT:
    case CURLE_SSL_CONNECT_ERROR: case CURLE_OPERATION_TIMEDOUT:
    case CURLE_SEND_ERROR: case CURLE_RECV_ERROR:
    case CURLE_GOT_NOTHING:   // closed without a reply
    case CURLE_PARTIAL_FILE:  // closed inside the body
    case CURLE_HTTP2: case CURLE_HTTP2_STREAM: return 1;
    default: return 0;
    }
}

// Positive return = length. -1 = retryable. 0 = permanent failure.
// The calling Blood function owns all slices throughout this synchronous call.
int64_t meat_post(const char *url, size_t url_len, const char *auth, size_t auth_len,
                  const char *data, size_t len, uint64_t timeout_ms, uint64_t anthropic,
                  unsigned char *dest, size_t cap) {
    pthread_once(&once, load_curl);
    if (!ready || !url_len || memchr(url, 0, url_len) ||
        (auth_len && (memchr(auth, 0, auth_len) || memchr(auth, '\r', auth_len) ||
                      memchr(auth, '\n', auth_len)))) return 0;
    CURL *easy = make_easy();
    if (!easy) return 0;
    struct output buffer = {dest, cap, 0};
    char *address = strndup(url, url_len);
    char *credential = auth_len ? strndup(auth, auth_len) : NULL;
    struct curl_slist *headers = NULL;
    int64_t result = 0;
    if (!address || (auth_len && !credential)) goto done;
    const char *fields[] = {"Content-Type: application/json", "Expect:",
        anthropic ? "anthropic-version: 2023-06-01" : NULL, credential};
    for (size_t i = 0; i < sizeof(fields)/sizeof(*fields); ++i) {
        if (!fields[i]) continue;
        struct curl_slist *next = append(headers, fields[i]);
        if (!next) goto done;
        headers = next;
    }
#define SET(key, value) do { if (option(easy, key, value) != CURLE_OK) goto done; } while (0)
    SET(CURLOPT_URL, address);
    SET(CURLOPT_PROTOCOLS_STR, "http,https");
    SET(CURLOPT_NOSIGNAL, 1L);
    SET(CURLOPT_TIMEOUT_MS, (long)timeout_ms);
    SET(CURLOPT_HTTPHEADER, headers);
    SET(CURLOPT_POSTFIELDSIZE_LARGE, (curl_off_t)len);
    SET(CURLOPT_POSTFIELDS, data);
    SET(CURLOPT_WRITEFUNCTION, receive);
    SET(CURLOPT_WRITEDATA, &buffer);
#undef SET
    CURLcode rc = perform(easy);
    long status = 0;
    info(easy, CURLINFO_RESPONSE_CODE, &status);
    int refused = status >= 400 && status < 500 && status != 408 && status != 429;
    if (rc == CURLE_OK) {
        if (status == 200 && buffer.used) result = (int64_t)buffer.used;
        else if (status == 200 || status == 408 || status == 429 || status >= 500) result = -1;
    } else if (!refused && dropped(rc)) result = -1;
done:
    cleanup(easy);
    free_list(headers);
    free(credential);
    free(address);
    return result;
}
