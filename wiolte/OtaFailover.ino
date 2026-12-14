/*
 * OtaFailover: OtaAgent plus a periodic "beat" sent through SORACOM Beam
 * HTTP entry points.  The device never knows the real servers: the SORACOM
 * console decides where an entry point goes.  Two ways (BEAT_SLOTS):
 *
 * 0 (default): one entry point (/s) whose destination is a DNS round-robin
 *   name listing every server.  Beam picks one address per request, and
 *   does not try another when that server fails (it answers 502), so the
 *   device simply sends the same request again, up to BEAT_TRIES times.
 *   While a majority of the servers is up (needed to write at all), each
 *   try reaches a working server with probability above 1/2.
 *
 * N (slots): N entry points (/s0 .. /sN-1), each naming one server
 *   (sN -> nN.<zone>, set in DNS).  A device sticks to the slot that
 *   answered last and moves on only on failure (anything but 2xx: Beam's
 *   400 for an unset slot, 5xx, no answer).  The first slot is the home
 *   slot, IMEI % BEAT_SLOTS, which spreads devices over the servers.  A
 *   device stays on its slot while powered (no periodic return, so an
 *   outage does not make all devices come back at once).  This does not
 *   depend on how Beam picks an address, and the console alone can move
 *   a slot to another server.
 *
 * Idempotency: the server keeps a value per device that only grows.  A
 * record is sent as "<value> <imei> <payload>"; the server writes it only if
 * the value is the current one, and answers with the next value.  The same
 * value again is a resend (answered as before, not written).  Value 0 is a
 * "hello" with no data: the server only reads and returns the current value,
 * so a repeated or late hello changes nothing.  After a 409 (stale value)
 * the device says hello again ("resync") and resends the same payload.
 *   beat <s>     send a beat every s seconds (0 stops); "beat now" sends one
 *   tmo <s>      wait at most s seconds for a reply (default 5)
 *
 * OtaAgent: runs network tests on command, so a host (e.g. Claude through
 * the web page's relay) can drive the board over USB serial without
 * reflashing or resetting it.  Every command ends with a line
 * "agent: done <command>" (or "agent: error ...").
 *
 *   http get <url>                 HTTP over a TCP socket (as WioOTA does)
 *   http post <url> <body>
 *   qhttp get <url>                the module's own HTTP client (AT+QHTTP*)
 *   qhttp post <url> <body>
 *   tcp <host> <port> <text>       raw TCP; \r \n \t \\ escapes in text
 *   at <command>                   any AT command, all reply lines
 *   rssi
 *   lte status | lte reattach | lte off | lte on
 *   repeat <n> <ms> <command>      run n times, ms apart; min/median/max
 *   ping
 * Built into WioOTA: poll off | poll on, interval <s>, offline-reset <s>,
 * reset; firmware over serial (@fw/@d/@end).
 */
#include <string>
#include <functional>
#include <time.h>
/* The AT passthrough needs the library's private AT port. */
#define private public
#include <WioLTEforArduino.h>
#undef private
#include <WioOTA.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#ifndef OTA_URL
#define OTA_URL	"http://beam.soracom.io:18080/"
#endif
#define APN	"soracom.io", "sora", "sora"

WioLTE Wio;
WioOTA Ota;

static char body[4097];
static int lteState;
static unsigned long lteTry;
static long lastMs;		/* duration of the last timed command, -1 if it failed */

static void out(const char *fmt, ...)
{
	char b[200];
	va_list ap;

	va_start(ap, fmt);
	vsnprintf(b, sizeof(b), fmt, ap);
	va_end(ap);
	Ota.print(b);
}

/* First bytes of a reply, on one line. */
static void preview(const char *s, int n)
{
	char b[81];
	int i;

	for (i = 0; i < n && i < 80; i++)
		b[i] = s[i] >= 0x20 && s[i] < 0x7f ? s[i] : '.';
	b[i] = 0;
	out("  body: %s%s\n", b, n > 80 ? "..." : "");
}

static void cmdHttp(bool post, const char *url, const char *data)
{
	int status, n;
	unsigned long t0 = millis();

	n = Ota.request(post ? "POST" : "GET", url, data, data ? strlen(data) : 0,
		body, sizeof(body), &status);
	lastMs = n < 0 ? -1 : (long)(millis() - t0);
	out("http: status %d, %d bytes, %lu ms\n", status, n, millis() - t0);
	if (n > 0)
		preview(body, n);
}

static void cmdQhttp(bool post, const char *url, const char *data)
{
	unsigned long t0 = millis();
	int n, code = -1;

	if (post) {
		bool ok = Wio.HttpPost(url, data ? data : "", &code);

		n = ok ? 0 : -1;
	} else {
		n = Wio.HttpGet(url, body, sizeof(body));
		code = n >= 0 ? 200 : -1;	/* HttpGet does not report the status */
	}
	lastMs = n < 0 ? -1 : (long)(millis() - t0);
	out("qhttp: status %d, %d bytes, %lu ms, error %d\n", code, n, millis() - t0,
		(int)Wio.GetLastError());
	if (n > 0)
		preview(body, n);
}

static void unescape(const char *in, char *o, int max)
{
	int n = 0;

	for (; *in && n < max - 1; in++) {
		if (*in == '\\' && in[1]) {
			in++;
			o[n++] = *in == 'r' ? '\r' : *in == 'n' ? '\n' : *in == 't' ? '\t' : *in;
		} else {
			o[n++] = *in;
		}
	}
	o[n] = 0;
}

static void cmdTcp(const char *host, int port, const char *text)
{
	static char tx[512];
	unsigned long t0 = millis(), t1, t2 = 0;
	int id, n, total = 0;

	unescape(text, tx, sizeof(tx));
	id = Wio.SocketOpen(host, port, WioLTE::SOCKET_TCP);
	t1 = millis();
	if (id < 0) {
		lastMs = -1;
		out("tcp: open failed after %lu ms (error %d)\n", t1 - t0, (int)Wio.GetLastError());
		return;
	}
	if (tx[0])
		Wio.SocketSend(id, tx);
	while (millis() - t1 < 15000) {
		n = Wio.SocketReceive(id, body + total, sizeof(body) - 1 - total, 2000);
		if (n > 0) {
			if (!t2)
				t2 = millis();
			total += n;
		} else if (t2 || n < 0) {
			break;
		}
		if ((int)sizeof(body) - 1 - total < 1500)
			break;
	}
	Wio.SocketClose(id);
	lastMs = millis() - t0;
	out("tcp: open %lu ms, first byte %lu ms, total %lu ms, %d bytes\n",
		t1 - t0, t2 ? t2 - t1 : 0UL, millis() - t0, total);
	if (total > 0)
		preview(body, total);
}

static void cmdAt(const char *cmd)
{
	std::string line;
	unsigned long t0 = millis();

	Wio._AtSerial.WriteCommand(cmd);
	while (millis() - t0 < 10000) {
		if (!Wio._AtSerial.ReadResponse("^(.*)$", 10000 - (millis() - t0), &line))
			break;
		if (line.empty())
			continue;
		out("  %s\n", line.c_str());
		if (line == "OK" || line == "ERROR" || line.compare(0, 11, "+CME ERROR:") == 0)
			break;
	}
	lastMs = millis() - t0;
}

static bool run(char *line);

/* repeat <n> <ms> <command>: timings of the commands that report one. */
static void cmdRepeat(int n, int gap, char *cmd)
{
	static long ms[200];
	int i, ok = 0, fail = 0;
	char copy[200];

	if (n < 1 || n > 200) {
		out("agent: error repeat count must be 1..200\n");
		return;
	}
	for (i = 0; i < n; i++) {
		snprintf(copy, sizeof(copy), "%s", cmd);	/* run() splits its argument */
		lastMs = -2;
		run(copy);
		if (lastMs >= 0)
			ms[ok++] = lastMs;
		else if (lastMs == -1)
			fail++;
		Ota.poll();		/* keep serial input (and polls, if on) going */
		if (i + 1 < n)
			delay(gap);
	}
	for (i = 1; i < ok; i++) {	/* insertion sort */
		long v = ms[i];
		int j = i - 1;

		while (j >= 0 && ms[j] > v) {
			ms[j + 1] = ms[j];
			j--;
		}
		ms[j + 1] = v;
	}
	if (ok)
		out("repeat: %d ok, %d failed; min %ld, median %ld, max %ld ms\n",
			ok, fail, ms[0], ms[ok / 2], ms[ok - 1]);
	else
		out("repeat: %d ok, %d failed\n", ok, fail);
}

/* Returns false for an unknown command. */
static bool run(char *line)
{
	char *verb = strtok(line, " "), *a, *b;
	int r, g, bl;

	if (verb == NULL)
		return true;
	if (strcmp(verb, "http") == 0 || strcmp(verb, "qhttp") == 0) {
		a = strtok(NULL, " ");			/* get | post */
		b = strtok(NULL, " ");			/* url */
		char *data = strtok(NULL, "");		/* rest: body */
		if (a == NULL || b == NULL) {
			out("agent: error usage: %s get|post <url> [body]\n", verb);
			return true;
		}
		bool post = strcmp(a, "post") == 0;
		if (verb[0] == 'h')
			cmdHttp(post, b, post ? data : NULL);
		else
			cmdQhttp(post, b, post ? data : NULL);
	} else if (strcmp(verb, "tcp") == 0) {
		a = strtok(NULL, " ");
		b = strtok(NULL, " ");
		char *text = strtok(NULL, "");
		if (a == NULL || b == NULL) {
			out("agent: error usage: tcp <host> <port> [text]\n");
			return true;
		}
		cmdTcp(a, atoi(b), text ? text : "");
	} else if (strcmp(verb, "at") == 0) {
		a = strtok(NULL, "");
		if (a == NULL) {
			out("agent: error usage: at <command>\n");
			return true;
		}
		cmdAt(a);
	} else if (strcmp(verb, "rssi") == 0) {
		out("rssi %d\n", Wio.GetReceivedSignalStrength());
	} else if (strcmp(verb, "lte") == 0) {
		a = strtok(NULL, " ");
		unsigned long t0 = millis();
		bool ok = false;
		if (a && strcmp(a, "status") == 0) {
			out("lte: state %s\n", lteState == 2 ? "up" : lteState == 1 ? "module on, not attached" : "module off / not answering");
			return true;
		}
		if (a && strcmp(a, "reattach") == 0) {
			Wio.Deactivate();
			ok = Wio.Activate(APN);
		} else if (a && strcmp(a, "off") == 0) {
			ok = Wio.TurnOff();
		} else if (a && strcmp(a, "on") == 0) {
			ok = Wio.TurnOnOrReset() && Wio.Activate(APN);
		} else {
			out("agent: error usage: lte status|reattach|off|on\n");
			return true;
		}
		lastMs = ok ? (long)(millis() - t0) : -1;
		lteState = strcmp(a, "off") == 0 ? 0 : ok ? 2 : 0;
		lteTry = millis();
		out("lte %s: %s, %lu ms\n", a, ok ? "ok" : "failed", millis() - t0);
	} else if (strcmp(verb, "repeat") == 0) {
		a = strtok(NULL, " ");
		b = strtok(NULL, " ");
		char *cmd = strtok(NULL, "");
		if (a == NULL || b == NULL || cmd == NULL) {
			out("agent: error usage: repeat <n> <ms> <command>\n");
			return true;
		}
		cmdRepeat(atoi(a), atoi(b), cmd);
	} else if (strcmp(verb, "ping") == 0) {
		out("pong\n");
	} else if (strcmp(verb, "led") == 0) {
		a = strtok(NULL, "");
		if (a == NULL || sscanf(a, "%d %d %d", &r, &g, &bl) != 3) {
			out("agent: error usage: led <r> <g> <b>\n");
			return true;
		}
		Wio.LedSetRGB(r, g, bl);
	} else {
		return false;
	}
	return true;
}

#define BEAT_BASE	"http://beam.soracom.io:8888/s"
#define BEAT_SLOTS	0	/* 0: one entry point (/s); N: slots /s0 .. /sN-1 */
#define BEAT_TRIES	4	/* tries per send with one entry point */
static unsigned long beatEvery = 60000, beatLast, beatSeq;
static int beatSlot, beatHome = -1;
static unsigned long ctr;	/* value from the server; 0: ask for it */
static const char *helloWhy = "boot";
static char imei[24], payload[64];
static bool pending;		/* payload not acknowledged yet: resend it */

static void beatSetHome()
{
	unsigned long r = 0;
	int i;

	if (Wio.GetIMEI(imei, sizeof(imei)) <= 0)
		return;
#if BEAT_SLOTS > 0
	for (i = 0; imei[i]; i++)
		if (imei[i] >= '0' && imei[i] <= '9')
			r = (r * 10 + (imei[i] - '0')) % BEAT_SLOTS;
	out("beat: imei %s, home slot s%d\n", imei, (int)r);
#else
	(void)i;
	out("beat: imei %s, one entry point\n", imei);
#endif
	beatHome = beatSlot = (int)r;
}

/*
 * Send body: through the slots, starting with the current one, or to the one
 * entry point up to BEAT_TRIES times.  2xx and 409 are answers from the
 * application; anything else moves to the next slot (or tries again).
 * Returns the status (-1: no answer anywhere), reply in rb.
 */
static int send(const char *body, char *rb, int rbn)
{
	char url[64];
	int i, s, n, st = -1;
	unsigned long t1;

#if BEAT_SLOTS > 0
	for (i = 0; i < BEAT_SLOTS; i++) {
		s = (beatSlot + i) % BEAT_SLOTS;
		snprintf(url, sizeof(url), BEAT_BASE "%d", s);
#else
	for (i = 0; i < BEAT_TRIES; i++) {
		s = i;		/* shown as the try number */
		snprintf(url, sizeof(url), "%s", BEAT_BASE);
#endif
		t1 = millis();
		n = Ota.request("POST", url, body, strlen(body), rb, rbn, &st);
		if (n >= 0 && ((st >= 200 && st < 300) || st == 409)) {
			while (n > 0 && (rb[n - 1] == '\n' || rb[n - 1] == '\r'))
				n--;
			rb[n < 0 ? 0 : n] = 0;
			out("  s%d %d %lu ms: %s -> %s\n", s, st, millis() - t1, body, rb);
			beatSlot = s;
			return st;
		}
		out("  s%d status %d after %lu ms: %s\n", s, st, millis() - t1, body);
	}
	return -1;
}

static void beat()
{
	char body[128], rb[128];
	int st, round;

	if (beatHome < 0)
		beatSetHome();
	if (beatHome < 0)
		return;
	if (!pending) {
		beatSeq++;
		snprintf(payload, sizeof(payload), "beat%lu", beatSeq);
		pending = true;
	}
	for (round = 0; round < 2; round++) {
		if (ctr == 0) {
			/* hello: no data, the server only reads (repeating it is harmless) */
			snprintf(body, sizeof(body), "0 %s %s", imei, helloWhy);
			if (send(body, rb, sizeof(rb)) / 100 != 2)
				break;
			ctr = strtoul(rb, NULL, 10);
			if (ctr == 0)
				break;
		}
		snprintf(body, sizeof(body), "%lu %s %s", ctr, imei, payload);
		st = send(body, rb, sizeof(rb));
		if (st / 100 == 2) {
			ctr = strtoul(rb, NULL, 10);	/* "<next value> ok <record>" */
			pending = false;
			out("beat %lu: done\n", beatSeq);
			return;
		}
		if (st != 409)
			break;
		/* not written: our value is stale (another device, a restored db) */
		ctr = 0;
		helloWhy = "resync";
	}
	out("beat %lu: not sent, will resend\n", beatSeq);
}

static void beatStep()
{
	if (lteState != 2 || beatEvery == 0 || millis() - beatLast < beatEvery)
		return;
	beatLast = millis();
	beat();
}

static void onCommand(const char *line)
{
	static char buf[1100];

	snprintf(buf, sizeof(buf), "%s", line);
	out("agent: run %s\n", line);
	if (strncmp(buf, "beat ", 5) == 0) {
		if (strcmp(buf + 5, "now") == 0)
			beat();
		else
			beatEvery = strtoul(buf + 5, NULL, 10) * 1000UL;
		out("agent: done %s (every %lu s)\n", line, beatEvery / 1000);
		return;
	}
	if (strncmp(buf, "tmo ", 4) == 0) {
		Ota.setTimeout(strtoul(buf + 4, NULL, 10) * 1000UL);
		out("agent: done %s\n", line);
		return;
	}
	if (run(buf))
		out("agent: done %s\n", line);
	else
		out("agent: error unknown command %s\n", line);
}

/*
 * LTE comes up in the background: serial commands (and serial flashing)
 * work from the first second, even with no SIM or no module answer.
 *   0: power the module on   1: attach   2: up
 */
static bool otaStarted;

static void lteStep()
{
	if (lteState == 2 || (lteTry && millis() - lteTry < 10000))
		return;
	lteTry = millis();
	if (lteState == 0) {
		SerialUSB.println("lte: power on");
		if (!Wio.TurnOnOrReset()) {
			SerialUSB.println("lte: module not responding, retry in 10 s (\"at AT\" to probe)");
			return;
		}
		lteState = 1;
		lteTry = 0;
	}
	SerialUSB.println("lte: attach soracom.io");
	if (!Wio.Activate(APN, 20000)) {
		SerialUSB.println("lte: attach failed (SIM / coverage?), retry in 10 s");
		return;
	}
	lteState = 2;
	SerialUSB.println("lte: connected, server " OTA_URL);
	Wio.LedSetRGB(0, 10, 0);
	if (!otaStarted) {
		otaStarted = true;
		Ota.begin(Wio, OTA_URL, 15000);
		Ota.setTimeout(5000);
		Ota.print("OtaFailover boot, crc=");
		Ota.println(Ota.currentCrc(), HEX);
	}
}

void setup()
{
	delay(200);
	SerialUSB.begin(115200);
	Wio.Init();
	Wio.PowerSupplyLTE(true);
	delay(500);
	Ota.setSerial(&SerialUSB);
	Ota.onCommand(onCommand);
	Wio.LedSetRGB(10, 10, 0);
	SerialUSB.println("OtaAgent: serial commands ready; LTE starting");
}

void loop()
{
	Ota.poll();		/* serial always; server polls once LTE is up */
	lteStep();
	beatStep();
}
