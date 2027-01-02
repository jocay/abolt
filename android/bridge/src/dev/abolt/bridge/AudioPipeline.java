package dev.abolt.bridge;

import android.content.AttributionSource;
import android.content.Context;
import android.content.ContextWrapper;
import android.media.AudioAttributes;
import android.media.AudioFormat;
import android.media.AudioRecord;
import android.media.MediaCodec;
import android.media.MediaFormat;
import android.media.MediaRecorder;
import android.os.SystemClock;
import android.system.Os;

import java.io.BufferedOutputStream;
import java.io.DataOutputStream;
import java.io.FileDescriptor;
import java.io.FileOutputStream;
import java.io.IOException;
import java.nio.ByteBuffer;

// Runs only in the shell-UID helper. stdout is a binary pipe to the parent.
final class AudioPipeline {
    static final int MAGIC = 0x4f505553;
    private static final int RATE = 48000;
    private static final int CHANNELS = 2;
    private static final int FRAME_BYTES = RATE / 50 * CHANNELS * 2;
    private static final int SOURCE = MediaRecorder.AudioSource.REMOTE_SUBMIX;

    private AudioPipeline() { }

    private static AudioRecord startRecord() throws Exception {
        AudioFormat format = new AudioFormat.Builder()
                .setSampleRate(RATE).setChannelMask(AudioFormat.CHANNEL_IN_STEREO)
                .setEncoding(AudioFormat.ENCODING_PCM_16BIT).build();
        int minimum = AudioRecord.getMinBufferSize(RATE, AudioFormat.CHANNEL_IN_STEREO,
                AudioFormat.ENCODING_PCM_16BIT);
        int buffer = Math.max(minimum, FRAME_BYTES * 4);
        // app_process has no Application. Attribute the record to the actual
        // shell UID rather than the system context's android package.
        Context shell = new ContextWrapper(null) {
            @Override public String getPackageName() { return "com.android.shell"; }
            @Override public String getOpPackageName() { return getPackageName(); }
            @Override public int getDeviceId() { return 0; }
            @Override public AttributionSource getAttributionSource() {
                return new AttributionSource.Builder(Os.getuid()).setPid(Os.getpid())
                        .setPackageName(getPackageName()).build();
            }
        };
        Exception first = null;
        for (int attempt = 0; attempt < 3; attempt++) {
            AudioRecord record = null;
            try {
                if (attempt == 2) {
                    record = new AudioRecord(SOURCE, RATE, AudioFormat.CHANNEL_IN_STEREO,
                            AudioFormat.ENCODING_PCM_16BIT, buffer);
                } else {
                    AudioRecord.Builder builder = new AudioRecord.Builder().setContext(shell)
                            .setAudioFormat(format).setBufferSizeInBytes(buffer);
                    if (attempt == 0) {
                        builder.setAudioSource(SOURCE);
                    } else {
                        AudioAttributes.Builder attrs = new AudioAttributes.Builder();
                        AudioAttributes.Builder.class.getMethod("setInternalCapturePreset", int.class)
                                .invoke(attrs, SOURCE);
                        AudioRecord.Builder.class.getMethod("setAudioAttributes", AudioAttributes.class)
                                .invoke(builder, attrs.build());
                    }
                    record = builder.build();
                }
                if (record.getState() != AudioRecord.STATE_INITIALIZED || record.getAudioSource() != SOURCE) {
                    throw new IOException("REMOTE_SUBMIX initialization failed");
                }
                record.startRecording();
                if (record.getRecordingState() != AudioRecord.RECORDSTATE_RECORDING) {
                    throw new IOException("REMOTE_SUBMIX did not start");
                }
                return record;
            } catch (Exception e) {
                if (record != null) record.release();
                if (first == null) first = e;
            }
        }
        throw new IOException("REMOTE_SUBMIX unavailable: " + first);
    }

    static void run() throws Exception {
        // If the bridge itself is killed, its end of the stdin pipe disappears
        // even when a vendor codec is stuck and stdout has stopped advancing.
        Thread parent = new Thread(() -> {
            try { System.in.read(); } catch (IOException ignored) { }
            android.os.Process.killProcess(Os.getpid());
        }, "abolt-audio-parent");
        parent.setDaemon(true);
        parent.start();
        try (DataOutputStream out = new DataOutputStream(
                new BufferedOutputStream(new FileOutputStream(FileDescriptor.out)))) {
            MediaFormat format = MediaFormat.createAudioFormat(MediaFormat.MIMETYPE_AUDIO_OPUS, RATE, CHANNELS);
            format.setInteger(MediaFormat.KEY_BIT_RATE, 64000);
            format.setInteger(MediaFormat.KEY_MAX_INPUT_SIZE, FRAME_BYTES);
            format.setInteger(MediaFormat.KEY_PCM_ENCODING, AudioFormat.ENCODING_PCM_16BIT);
            MediaCodec codec = MediaCodec.createEncoderByType(MediaFormat.MIMETYPE_AUDIO_OPUS);
            try {
                codec.configure(format, null, null, MediaCodec.CONFIGURE_FLAG_ENCODE);
                codec.start();
                AudioRecord record = startRecord();
                try {
                    out.writeInt(MAGIC);
                    out.flush();
                    encode(record, codec, out);
                } finally {
                    record.release();
                }
            } finally {
                codec.release();
            }
        }
    }

    private static void encode(AudioRecord record, MediaCodec codec, DataOutputStream out) throws Exception {
        byte[] pcm = new byte[FRAME_BYTES];
        byte[] opus = new byte[4096];
        MediaCodec.BufferInfo info = new MediaCodec.BufferInfo();
        int filled = 0;
        long pts = System.nanoTime() / 1000;
        long lastWrite = SystemClock.elapsedRealtime();
        while (true) {
            if (filled < pcm.length) {
                int n = record.read(pcm, filled, pcm.length - filled, AudioRecord.READ_NON_BLOCKING);
                if (n < 0) throw new IOException("AudioRecord read failed: " + n);
                filled += n;
                if (n == 0) SystemClock.sleep(3);
            }
            if (filled == pcm.length) {
                int index = codec.dequeueInputBuffer(5000);
                if (index >= 0) {
                    ByteBuffer input = codec.getInputBuffer(index);
                    if (input == null || input.capacity() < pcm.length) throw new IOException("Short Opus input buffer");
                    input.clear().put(pcm);
                    codec.queueInputBuffer(index, 0, pcm.length, pts, 0);
                    pts += 20000;
                    filled = 0;
                }
            }
            while (true) {
                int index = codec.dequeueOutputBuffer(info, 0);
                if (index < 0) break;
                try {
                    if ((info.flags & MediaCodec.BUFFER_FLAG_END_OF_STREAM) != 0) throw new IOException("Opus ended");
                    if (info.size <= 0 || (info.flags & MediaCodec.BUFFER_FLAG_CODEC_CONFIG) != 0) continue;
                    ByteBuffer data = codec.getOutputBuffer(index);
                    if (data == null || info.size > opus.length) throw new IOException("Invalid Opus output buffer");
                    data.position(info.offset).limit(info.offset + info.size);
                    data.get(opus, 0, info.size);
                    out.writeInt(info.size);
                    out.writeLong(info.presentationTimeUs);
                    out.write(opus, 0, info.size);
                    out.flush();
                    lastWrite = SystemClock.elapsedRealtime();
                } finally {
                    codec.releaseOutputBuffer(index, false);
                }
            }
            if (SystemClock.elapsedRealtime() - lastWrite >= 1000) {
                out.writeInt(0);
                out.flush();
                lastWrite = SystemClock.elapsedRealtime();
                pts = System.nanoTime() / 1000;
            }
        }
    }
}
