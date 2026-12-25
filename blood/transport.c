// Bridge to the system libcurl. Resolve on first network use so
// offline replays and cache hits don't load libcurl and its TLS libraries.
#define _GNU_SOURCE
#include <curl/curl.h>
#include <dlfcn.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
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
static const char *(*describe)(CURLcode);
static int ready;

// macOS keeps its libraries in a cache, so this path loads without being a file.
#ifdef __APPLE__
#define LIBCURL "/usr/lib/libcurl.4.dylib"
#else
#define LIBCURL "libcurl.so.4"
#endif

static void load_curl(void) {
    void *lib = dlopen(LIBCURL, RTLD_NOW | RTLD_LOCAL);
    if (!lib) return;
    CURLcode (*init)(long) = dlsym(lib, "curl_global_init");
    make_easy = dlsym(lib, "curl_easy_init");
    option = dlsym(lib, "curl_easy_setopt");
    perform = dlsym(lib, "curl_easy_perform");
    info = dlsym(lib, "curl_easy_getinfo");
    cleanup = dlsym(lib, "curl_easy_cleanup");
    append = dlsym(lib, "curl_slist_append");
    free_list = dlsym(lib, "curl_slist_free_all");
    describe = dlsym(lib, "curl_easy_strerror");
    ready = describe && init && make_easy && option && perform && info && cleanup &&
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

// Set on the threads of concurrent transfers, where it asks for an early end.
static _Thread_local atomic_int *cancel;
static int cancelled(void *context, curl_off_t a, curl_off_t b, curl_off_t c, curl_off_t d) {
    (void)a; (void)b; (void)c; (void)d;
    return atomic_load((atomic_int *)context);
}

// A provider asking for a slower pace: -2 less the seconds of its Retry-After.
// OpenAI also answers 429 when out of credit, where no pace helps.
static int64_t throttled(CURL *easy, const struct output *body) {
    curl_off_t wait = 0;
    if (memmem(body->data, body->used, "insufficient_quota", 18)) return -1;
    if (info(easy, CURLINFO_RETRY_AFTER, &wait) != CURLE_OK || wait < 0) wait = 0;
    return -2 - (int64_t)(wait < 86400 ? wait : 86400);
}

// Leaves the reason for a failure where the reply would be, ending in a zero.
static void explain(struct output *out, long status, const char *reason) {
    char text[3072];
    if (status && status != 200)
        snprintf(text, sizeof(text), "API %ld: %.*s", status,
                 (int)(out->used < 2000 ? out->used : 2000), (const char *)out->data);
    else snprintf(text, sizeof(text), "%s", reason);
    size_t n = strlen(text) + 1;
    if (n <= out->capacity) memcpy(out->data, text, n);
}

// Positive return = length. -1 = retryable. Below -1 = throttled. 0 = permanent failure.
// The calling Blood function owns all slices throughout this synchronous call.
int64_t meat_post(const char *url, size_t url_len, const char *auth, size_t auth_len,
                  const char *data, size_t len, uint64_t timeout_ms, uint64_t anthropic,
                  unsigned char *dest, size_t cap) {
    struct output buffer = {dest, cap, 0};
    explain(&buffer, 0, "could not start the request");
    pthread_once(&once, load_curl);
    if (!ready) explain(&buffer, 0, "could not load the system's libcurl");
    if (!ready || !url_len || memchr(url, 0, url_len) ||
        (auth_len && (memchr(auth, 0, auth_len) || memchr(auth, '\r', auth_len) ||
                      memchr(auth, '\n', auth_len)))) return 0;
    CURL *easy = make_easy();
    if (!easy) return 0;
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
    if (cancel) {
        SET(CURLOPT_XFERINFOFUNCTION, cancelled);
        SET(CURLOPT_XFERINFODATA, cancel);
        SET(CURLOPT_NOPROGRESS, 0L);
    }
#undef SET
    CURLcode rc = perform(easy);
    long status = 0;
    info(easy, CURLINFO_RESPONSE_CODE, &status);
    int refused = status >= 400 && status < 500 && status != 408 && status != 429;
    if (rc == CURLE_OK) {
        if (status == 200 && buffer.used) result = (int64_t)buffer.used;
        else if (status == 429 || status == 503 || status == 529) result = throttled(easy, &buffer);
        else if (status == 200 || status == 408 || status >= 500) result = -1;
    } else if (!refused && dropped(rc)) result = -1;
    if (result <= 0) explain(&buffer, status, rc == CURLE_OK ? "empty reply" : describe(rc));
done:
    cleanup(easy);
    free_list(headers);
    free(credential);
    free(address);
    return result;
}

// One transfer on its own thread, for callers that can't block. It owns copies
// of its inputs, since Blood only lends slices for the length of a call.
struct job {
    pthread_t thread;
    atomic_int cancel, done;
    size_t url_len, auth_len, len, cap;
    uint64_t timeout_ms, anthropic;
    int64_t result;
    unsigned char *reply;
    char text[];
};

static void *run_job(void *context) {
    struct job *job = context;
    const char *auth = job->text + job->url_len, *data = auth + job->auth_len;
    cancel = &job->cancel;
    job->result = meat_post(job->text, job->url_len, auth, job->auth_len, data, job->len,
                            job->timeout_ms, job->anthropic, job->reply, job->cap);
    atomic_store(&job->done, 1);
    return NULL;
}

// Returns a handle for meat_poll and meat_take, or 0 if no thread can start.
int64_t meat_start(const char *url, size_t url_len, const char *auth, size_t auth_len,
                   const char *data, size_t len, uint64_t timeout_ms, uint64_t anthropic, uint64_t cap) {
    struct job *job = calloc(1, sizeof(*job) + url_len + auth_len + len);
    if (!job) return 0;
    job->url_len = url_len, job->auth_len = auth_len, job->len = len, job->cap = cap;
    job->timeout_ms = timeout_ms, job->anthropic = anthropic;
    if (url_len) memcpy(job->text, url, url_len);
    if (auth_len) memcpy(job->text + url_len, auth, auth_len);
    if (len) memcpy(job->text + url_len + auth_len, data, len);
    job->reply = malloc(cap < 4096 ? 4096 : cap);
    if (job->reply && pthread_create(&job->thread, NULL, run_job, job) == 0) return (int64_t)(intptr_t)job;
    free(job->reply);
    free(job);
    return 0;
}

// INT64_MIN while the transfer runs, then its meat_post result. A cancelled
// transfer still has to be polled to its end.
int64_t meat_poll(int64_t handle, uint64_t stop) {
    struct job *job = (struct job *)(intptr_t)handle;
    if (stop) atomic_store(&job->cancel, 1);
    return atomic_load(&job->done) ? job->result : INT64_MIN;
}

// Copies the reply out and frees the finished transfer.
int64_t meat_take(int64_t handle, unsigned char *dest, size_t cap) {
    struct job *job = (struct job *)(intptr_t)handle;
    pthread_join(job->thread, NULL);
    size_t n = job->result > 0 ? (size_t)job->result : strlen((char *)job->reply) + 1;
    if (n <= cap) memcpy(dest, job->reply, n);
    free(job->reply);
    free(job);
    return 0;
}
