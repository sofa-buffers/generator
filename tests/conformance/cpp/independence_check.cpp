// Two decoders of one message type are independent of each other (generator#822).
//
// A decoder may stop in the middle of an array and go on later. With the
// corelib-c-cpp wrapper the state of that array once was a function-local static
// in the generated code: one per program, so a second decoder of the same type
// wrote into the first one's message. No test saw it, because every one of them
// ran a single decoder at a time.
//
// Built once per profile, for the `independent` schema in run.sh, which has an
// array of every kind that is read through a collector. A message decoded wrongly
// re-encodes to other bytes, so the bytes are what is compared.
#include <atomic>
#include <cstdint>
#include <cstdio>
#include <string>
#include <thread>
#include <vector>

#ifdef SOFAB_STREAM_LIMITS
#define SOFAB_STREAM_ARGS {sofab::Limits{SIZE_MAX}}
#else
#define SOFAB_STREAM_ARGS
#endif

using Msg = MSG_TYPE;
using Bytes = std::vector<std::uint8_t>;

static int failures = 0;

// Three values that name their message, in a list of any element type.
template <typename L> static void fill(L &list, char c)
{
    for (char i : {'1', '2', '3'}) {
        const char text[] = {c, i, 0};
        list.emplace_back();
        list.back() = text;
    }
}

template <typename L> static void fillBlobs(L &list, char c)
{
    for (std::uint8_t i : {1, 2}) {
        list.emplace_back();
        list.back() = {static_cast<std::uint8_t>(c), i};
    }
}

static Msg make(char c)
{
    const auto n = static_cast<std::uint8_t>(c);
    Msg m;
    fill(m.names, c);
    fillBlobs(m.blobs, c);
    for (int i = 0; i < 2; i++) {
        m.items.emplace_back();
        m.items.back().n = n;
        fill(m.items.back().tags, c);
        m.rows.emplace_back();
        fill(m.rows.back(), c);
        m.flags.emplace_back();
        m.flags.back().push_back(c == 'a');
        m.flags.back().push_back(c != 'a');
        m.nums.emplace_back();
        m.nums.back().push_back(n);
        m.nums.back().push_back(n);
        m.cube.emplace_back();
        for (int k = 0; k < 2; k++) {
            m.cube.back().emplace_back();
            fill(m.cube.back().back(), c);
        }
        m.picks.emplace_back();
        fill(m.picks.back().mutable_list(), c);
    }
    fill(m.pick.mutable_list(), c);
    return m;
}

static Bytes encode(const Msg &m)
{
    Bytes out(4096);
    std::size_t used = 0;
    if (m.encodeTo(out.data(), out.size(), used) != sofab::Error::None) return {};
    out.resize(used);
    return out;
}

static void expect(const Msg &got, const Bytes &want, const char *who, std::size_t cut, std::size_t other)
{
    if (encode(got) == want) return;
    if (failures++ < 10)
        std::printf("FAIL: message %s differs, decoder A stopped at byte %zu, B at %zu\n", who, cut, other);
}

int main()
{
    const Bytes a = encode(make('a')), b = encode(make('b'));
    if (a.empty() || b.empty() || a == b) {
        std::printf("FAIL: the two messages did not encode\n");
        return 1;
    }

    // Stop decoder A at every byte, run B as far or to its end, go on with A.
    for (std::size_t cut = 0; cut <= a.size(); cut++) {
        for (const std::size_t other : {cut < b.size() ? cut : b.size(), b.size()}) {
            sofab::IStreamObject<Msg> ia SOFAB_STREAM_ARGS, ib SOFAB_STREAM_ARGS;
            (void)ia.feed(a.data(), cut);
            (void)ib.feed(b.data(), other);
            const auto ra = ia.feed(a.data() + cut, a.size() - cut);
            const auto rb = ib.feed(b.data() + other, b.size() - other);
            if (!ra.ok() || !rb.ok()) {
                if (failures++ < 10) std::printf("FAIL: a valid message was refused, stopped at byte %zu\n", cut);
                continue;
            }
            expect(*ia, a, "A", cut, other);
            expect(*ib, b, "B", cut, other);
        }
    }

    // And both at the same time.
    std::atomic<int> wrong{0};
    const auto decode = [&wrong](const Bytes &wire) {
        for (int i = 0; i < 20000; i++) {
            Msg m;
            if (!Msg::try_decode(wire.data(), wire.size(), m).ok() || encode(m) != wire) wrong++;
        }
    };
    std::thread ta(decode, std::cref(a)), tb(decode, std::cref(b));
    ta.join();
    tb.join();
    if (wrong != 0) {
        std::printf("FAIL: %d of 40000 messages decoded wrongly in two threads\n", wrong.load());
        failures++;
    }

    if (failures != 0) return 1;
    std::printf("two decoders of one type are independent: %zu stops, 2 threads\n", a.size() + 1);
    return 0;
}
