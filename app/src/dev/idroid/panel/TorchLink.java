// SPDX-License-Identifier: GPL-3.0-or-later

package dev.idroid.panel;

import android.annotation.TargetApi;
import android.content.Context;
import android.hardware.camera2.CameraAccessException;
import android.hardware.camera2.CameraCharacteristics;
import android.hardware.camera2.CameraManager;
import android.net.LocalSocket;
import android.net.LocalSocketAddress;
import android.os.Build;
import android.os.Handler;
import android.os.HandlerThread;
import android.util.Log;

import java.io.File;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.nio.ByteBuffer;
import java.nio.ByteOrder;

/**
 * The client end of ikernel's torch link (kernel/hostlink.h): bridges iOS flashlight
 * requests (/dev/idroid-torch) to Android's hardware camera LED via CameraManager
 * (setTorchMode / API 33+ turnOnTorchWithStrengthLevel, neither of which requires the
 * CAMERA permission). Reconnects for as long as the app process lives and turns the torch
 * off if iDroid turned it on and the guest disconnects or shuts down.
 */
final class TorchLink {
    private static final String TAG = "iDroid";
    static final int REQUEST_MAGIC = 0x52544449;  // 'IDTR'
    static final int STATUS_MAGIC = 0x53544449;   // 'IDTS'
    static final int FLAG_AVAILABLE = 1 << 0;
    static final int FLAG_ON = 1 << 1;
    static final int FLAG_HAS_FLASH = 1 << 2;

    private static TorchLink instance;

    private final Context app;
    private final Object lock = new Object();
    private final Object hwLock = new Object();
    private CameraManager cm;
    private String cameraId;
    private int maxStrength;
    private boolean available;
    private boolean on;
    private int strength;
    private boolean hwOn;              // last hardware ON/OFF state commanded or settled
    private boolean ownedOn;           // true while iDroid itself holds the LED on
    private int pendingOnCallbacks;    // onTorchModeChanged(true) still expected from our ONs
    private int pendingOffCallbacks;   // onTorchModeChanged(false) still expected from our OFFs
    private byte[] lastStatus;
    private boolean fresh;
    private LocalSocket socket;
    private boolean started;

    private TorchLink(Context c) {
        app = c;
    }

    static File socketPath(Context c) {
        return new File(Kernel.home(c), "torch.sock");
    }

    static synchronized void start(Context c) {
        if (instance == null) instance = new TorchLink(c.getApplicationContext());
        instance.begin();
    }

    /** Turns the LED off if iDroid turned it on (e.g. on Kernel.shutdown()). */
    static void turnOff() {
        TorchLink t;
        synchronized (TorchLink.class) {
            t = instance;
        }
        if (t != null) t.turnOffIfOwned();
    }

    static int levelToStrength(float level, int maxStrength) {
        if (maxStrength <= 1) return 1;
        float clamped = Math.max(0.0f, Math.min(1.0f, level));
        return Math.max(1, Math.min(maxStrength, Math.round(clamped * maxStrength)));
    }

    static float strengthToLevel(boolean on, int strength, int maxStrength) {
        if (!on || maxStrength <= 0) return 0.0f;
        if (maxStrength <= 1) return 1.0f;
        int clamped = Math.max(1, Math.min(maxStrength, strength));
        return (float) clamped / (float) maxStrength;
    }

    private void begin() {
        if (started) return;
        started = true;
        cm = app.getSystemService(CameraManager.class);
        probeHardware();
        synchronized (lock) {
            available = cameraId != null;
            on = false;
            strength = 0;
            hwOn = false;
            ownedOn = false;
            pendingOnCallbacks = 0;
            pendingOffCallbacks = 0;
        }
        publishStatus();
        if (cm != null && cameraId != null) {
            HandlerThread cbThread = new HandlerThread("torch-callback");
            cbThread.start();
            Handler handler = new Handler(cbThread.getLooper());
            try {
                cm.registerTorchCallback(new CameraManager.TorchCallback() {
                    @Override
                    public void onTorchModeUnavailable(String id) {
                        if (!cameraId.equals(id)) return;
                        synchronized (lock) {
                            available = false;
                            on = false;
                            strength = 0;
                            if (pendingOffCallbacks > 0) {
                                pendingOffCallbacks--;
                            } else if (pendingOnCallbacks == 0) {
                                hwOn = false;
                                ownedOn = false;
                            }
                        }
                        publishStatus();
                    }

                    @Override
                    public void onTorchModeChanged(String id, boolean enabled) {
                        if (!cameraId.equals(id)) return;
                        int cur = 0;
                        if (enabled) {
                            cur = (Build.VERSION.SDK_INT >= 33 && maxStrength > 1)
                                    ? readStrengthLevel() : 1;
                        }
                        synchronized (lock) {
                            available = true;
                            on = enabled;
                            strength = enabled ? cur : 0;
                            if (enabled) {
                                if (pendingOnCallbacks > 0) {
                                    pendingOnCallbacks--;
                                } else if (pendingOffCallbacks == 0) {
                                    hwOn = true;
                                }
                            } else if (pendingOffCallbacks > 0) {
                                pendingOffCallbacks--;
                            } else if (pendingOnCallbacks == 0) {
                                hwOn = false;
                                ownedOn = false;
                            }
                        }
                        publishStatus();
                    }

                    @Override
                    public void onTorchStrengthLevelChanged(String id, int newStrengthLevel) {
                        if (!cameraId.equals(id)) return;
                        int clamped = Math.max(0, Math.min(maxStrength, newStrengthLevel));
                        synchronized (lock) {
                            available = true;
                            strength = clamped;
                            on = clamped > 0;
                            if (!on && pendingOnCallbacks == 0 && pendingOffCallbacks == 0) {
                                hwOn = false;
                                ownedOn = false;
                            }
                        }
                        publishStatus();
                    }
                }, handler);
            } catch (RuntimeException e) {
                Log.w(TAG, "cannot register torch callback", e);
            }
        }
        new Thread(this::run, "torch-link").start();
    }

    private void probeHardware() {
        if (cm == null) return;
        String fallbackId = null;
        int fallbackMax = 0;
        try {
            for (String id : cm.getCameraIdList()) {
                CameraCharacteristics cc = cm.getCameraCharacteristics(id);
                Boolean has = cc.get(CameraCharacteristics.FLASH_INFO_AVAILABLE);
                if (!Boolean.TRUE.equals(has)) continue;
                int max = maxStrengthFor(cc);
                Integer facing = cc.get(CameraCharacteristics.LENS_FACING);
                if (facing != null && facing == CameraCharacteristics.LENS_FACING_BACK) {
                    cameraId = id;
                    maxStrength = max;
                    return;
                }
                if (fallbackId == null) {
                    fallbackId = id;
                    fallbackMax = max;
                }
            }
        } catch (CameraAccessException | RuntimeException e) {
            Log.w(TAG, "cannot query camera flash", e);
        }
        cameraId = fallbackId;
        maxStrength = fallbackMax;
    }

    private static int maxStrengthFor(CameraCharacteristics cc) {
        if (Build.VERSION.SDK_INT >= 33) {
            Integer max = maxStrengthApi33(cc);
            if (max != null && max > 1) return max;
        }
        return 1;
    }

    @TargetApi(33)
    private static Integer maxStrengthApi33(CameraCharacteristics cc) {
        return cc.get(CameraCharacteristics.FLASH_INFO_STRENGTH_MAXIMUM_LEVEL);
    }

    @TargetApi(33)
    private int readStrengthLevel() {
        try {
            int level = cm.getTorchStrengthLevel(cameraId);
            return level > 0 ? Math.min(maxStrength, level) : maxStrength;
        } catch (CameraAccessException | RuntimeException e) {
            return maxStrength;
        }
    }

    @TargetApi(33)
    private void turnOnWithStrengthApi33(int strengthLevel) throws CameraAccessException {
        cm.turnOnTorchWithStrengthLevel(cameraId, strengthLevel);
    }

    private void publishStatus() {
        ByteBuffer b = ByteBuffer.allocate(16).order(ByteOrder.LITTLE_ENDIAN);
        synchronized (lock) {
            int flags = 0;
            if (cameraId != null) flags |= FLAG_HAS_FLASH;
            if (cameraId != null && available) flags |= FLAG_AVAILABLE;
            if (cameraId != null && on) flags |= FLAG_ON;
            float level = strengthToLevel(cameraId != null && on, strength, maxStrength);
            b.putInt(STATUS_MAGIC);
            b.putInt(flags);
            b.putInt(cameraId != null ? maxStrength : 0);
            b.putFloat(level);
            lastStatus = b.array();
            fresh = true;
            lock.notifyAll();
        }
    }

    private void applyRequest(LocalSocket s, boolean wantOn, float level) {
        if (Float.isNaN(level) || Float.isInfinite(level) || level <= 0.0f) {
            wantOn = false;
        }
        synchronized (hwLock) {
            synchronized (lock) {
                if (socket != s) return;
            }
            if (cm == null || cameraId == null) {
                publishStatus();
                return;
            }
            try {
                if (wantOn) {
                    int target = levelToStrength(level, maxStrength);
                    boolean transition;
                    synchronized (lock) {
                        transition = !hwOn;
                        if (transition) pendingOnCallbacks++;
                    }
                    try {
                        if (Build.VERSION.SDK_INT >= 33 && maxStrength > 1) {
                            turnOnWithStrengthApi33(target);
                        } else {
                            cm.setTorchMode(cameraId, true);
                            target = 1;
                        }
                    } catch (CameraAccessException | IllegalArgumentException | SecurityException e) {
                        if (transition) {
                            synchronized (lock) {
                                if (pendingOnCallbacks > 0) pendingOnCallbacks--;
                            }
                        }
                        throw e;
                    }
                    synchronized (lock) {
                        hwOn = true;
                        available = true;
                        on = true;
                        strength = target;
                        ownedOn = true;
                    }
                } else {
                    boolean transition;
                    synchronized (lock) {
                        transition = hwOn;
                        hwOn = false;
                        ownedOn = false;
                        if (transition) pendingOffCallbacks++;
                    }
                    try {
                        cm.setTorchMode(cameraId, false);
                    } catch (CameraAccessException | IllegalArgumentException | SecurityException e) {
                        if (transition) {
                            synchronized (lock) {
                                if (pendingOffCallbacks > 0) pendingOffCallbacks--;
                            }
                        }
                        throw e;
                    }
                    synchronized (lock) {
                        on = false;
                        strength = 0;
                    }
                }
            } catch (CameraAccessException | IllegalArgumentException | SecurityException e) {
                Log.w(TAG, "cannot set torch mode (" + wantOn + ")", e);
                synchronized (lock) {
                    if (e instanceof CameraAccessException) available = false;
                    on = false;
                    strength = 0;
                    hwOn = false;
                    ownedOn = false;
                }
            }
        }
        publishStatus();
    }

    private void turnOffIfOwned() {
        synchronized (hwLock) {
            turnOffIfOwnedLocked();
        }
    }

    private void turnOffIfOwnedLocked() {
        boolean shouldTurnOff;
        boolean transition;
        synchronized (lock) {
            shouldTurnOff = ownedOn && cm != null && cameraId != null;
            transition = shouldTurnOff && hwOn;
            ownedOn = false;
            if (shouldTurnOff) hwOn = false;
            if (transition) pendingOffCallbacks++;
        }
        if (!shouldTurnOff) return;
        try {
            cm.setTorchMode(cameraId, false);
            synchronized (lock) {
                on = false;
                strength = 0;
            }
        } catch (CameraAccessException | RuntimeException e) {
            if (transition) {
                synchronized (lock) {
                    if (pendingOffCallbacks > 0) pendingOffCallbacks--;
                }
            }
            Log.w(TAG, "cannot turn torch off", e);
        }
    }

    private void run() {
        while (true) {
            byte[] status = null;
            LocalSocket s = null;
            boolean interrupted = false;
            synchronized (lock) {
                while (!fresh) {
                    try {
                        lock.wait();
                    } catch (InterruptedException e) {
                        interrupted = true;
                        break;
                    }
                }
                if (!interrupted) {
                    status = lastStatus;
                    fresh = false;
                    s = socket;
                }
            }
            if (interrupted) {
                turnOffIfOwned();
                return;
            }
            try {
                if (s == null) s = connect();
                OutputStream out = s.getOutputStream();
                out.write(status);
                out.flush();
            } catch (IOException e) {
                lost(s);
                try {
                    Thread.sleep(1000);
                } catch (InterruptedException x) {
                    turnOffIfOwned();
                    return;
                }
            }
        }
    }

    private LocalSocket connect() throws IOException {
        LocalSocket s = new LocalSocket();
        try {
            s.connect(new LocalSocketAddress(socketPath(app).getPath(), LocalSocketAddress.Namespace.FILESYSTEM));
            if (s.getPeerCredentials().getUid() != android.os.Process.myUid())
                throw new IOException("unexpected torch socket peer");
        } catch (IOException e) {
            s.close();
            throw e;
        }
        synchronized (lock) {
            socket = s;
        }
        new Thread(() -> readLoop(s), "torch-link-rx").start();
        return s;
    }

    private void readLoop(LocalSocket s) {
        byte[] pkt = new byte[12];
        try {
            InputStream in = s.getInputStream();
            while (true) {
                int have = 0;
                while (have < pkt.length) {
                    int n = in.read(pkt, have, pkt.length - have);
                    if (n < 0) return;
                    have += n;
                }
                ByteBuffer b = ByteBuffer.wrap(pkt).order(ByteOrder.LITTLE_ENDIAN);
                int magic = b.getInt();
                if (magic != REQUEST_MAGIC) return;
                int wantOn = b.getInt();
                float level = b.getFloat();
                if (wantOn != 0 && wantOn != 1) return;
                applyRequest(s, wantOn != 0, level);
            }
        } catch (IOException ignored) {
        } finally {
            lost(s);
        }
    }

    private void lost(LocalSocket s) {
        boolean dropped;
        synchronized (hwLock) {
            synchronized (lock) {
                if (socket != s) return;
                socket = null;
                fresh = true;
                dropped = s != null;
                lock.notifyAll();
            }
            if (dropped) turnOffIfOwnedLocked();
        }
        if (s != null) {
            try {
                s.close();
            } catch (IOException ignored) {
            }
        }
    }
}
