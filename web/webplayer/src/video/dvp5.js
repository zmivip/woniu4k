// Real-time WebGL2 Dolby Vision Profile 5 (IPTPQc2) color-correction renderer.
//
// When a browser lacks hardware `dvh1` Dolby Vision decoding (e.g. Chromium on
// macOS/Linux/Windows without DV extensions), decoding a Profile 5 HEVC stream
// as `hvc1` yields purple/green frames because Chromium interprets the IPTPQc2
// planes (I, P, T) as standard YCbCr.
//
// This renderer reads each decoded video frame via WebGL2, inverts the browser's
// YCbCr->RGB transform back to approximate (I, P, T), applies the Dolby IPTPQc2
// -> LMS' -> PQ EOTF -> BT.2020 -> BT.709 pipeline with filmic highlight roll-off,
// and draws the corrected frame on an aligned overlay canvas. It is automatically
// bypassed whenever hardware `dvh1` is active and can be toggled live in the UI.

const VERT_SRC = `#version 300 es
in vec2 aPos;
out vec2 vUv;
void main() {
  vUv = vec2(aPos.x * 0.5 + 0.5, 0.5 - aPos.y * 0.5);
  gl_Position = vec4(aPos, 0.0, 1.0);
}
`;

const FRAG_SRC = `#version 300 es
precision highp float;
uniform sampler2D uTex;
uniform int uMatrix;     // 9 = BT.2020, otherwise BT.709
uniform int uFullRange;  // 1 = full range, 0 = limited range
in vec2 vUv;
out vec4 fragColor;

// ST 2084 PQ EOTF: signal [0..1] -> linear [0..1] (where 1.0 = 10000 nits)
vec3 pqEotf(vec3 n) {
  const float m1 = 0.1593017578125;
  const float m2 = 78.84375;
  const float c1 = 0.8359375;
  const float c2 = 18.8515625;
  const float c3 = 18.6875;
  vec3 p = pow(clamp(n, 0.0, 1.0), vec3(1.0 / m2));
  vec3 num = max(p - c1, 0.0);
  vec3 den = max(c2 - c3 * p, 1e-6);
  return pow(num / den, vec3(1.0 / m1));
}

// Filmic highlight tone-mapping (ACES-like curve) into SDR [0..1]
vec3 toneMapFilmic(vec3 x) {
  const float a = 2.51;
  const float b = 0.03;
  const float c = 2.43;
  const float d = 0.59;
  const float e = 0.14;
  return clamp((x * (a * x + b)) / (x * (c * x + d) + e), 0.0, 1.0);
}

vec3 linearToSrgb(vec3 c) {
  vec3 lo = c * 12.92;
  vec3 hi = 1.055 * pow(max(c, 0.0), vec3(1.0 / 2.4)) - 0.055;
  return mix(lo, hi, step(vec3(0.0031308), c));
}

void main() {
  vec3 rgb = texture(uTex, vUv).rgb;

  // 1) Invert browser YCbCr->RGB back to encoded (Y, Cb, Cr) in [0..1] / [-0.5..0.5]
  float kr = (uMatrix == 9) ? 0.2627 : 0.2126;
  float kb = (uMatrix == 9) ? 0.0593 : 0.0722;
  float kg = 1.0 - kr - kb;

  float y  = kr * rgb.r + kg * rgb.g + kb * rgb.b;
  float cb = (rgb.b - y) / (2.0 * (1.0 - kb));
  float cr = (rgb.r - y) / (2.0 * (1.0 - kr));

  // Undo limited-range expansion when Chromium decoded full-range IPTPQc2 as limited YCbCr
  float I = (uFullRange == 1) ? y : clamp((y * 219.0 + 16.0) / 255.0, 0.0, 1.0);
  float P = (uFullRange == 1) ? cb : (cb * (224.0 / 255.0));
  float T = (uFullRange == 1) ? cr : (cr * (224.0 / 255.0));

  // 2) Dolby IPTPQc2 -> nonlinear LMS' (PQ domain)
  vec3 lmsPq = vec3(
    I + 0.097569 * P + 0.205226 * T,
    I - 0.113880 * P + 0.133217 * T,
    I + 0.032615 * P - 0.676887 * T
  );

  // 3) PQ EOTF -> linear LMS (normalized 1.0 = 10000 nits)
  vec3 lms = pqEotf(lmsPq);

  // 4) Linear LMS -> Linear BT.2020 RGB (inverse ITU-R BT.2100 LMS matrix)
  vec3 rgb2020 = vec3(
     3.43661 * lms.x - 2.50645 * lms.y + 0.06984 * lms.z,
    -0.79133 * lms.x + 1.98360 * lms.y - 0.19227 * lms.z,
    -0.02595 * lms.x - 0.09891 * lms.y + 1.12486 * lms.z
  );

  // 5) Linear BT.2020 -> Linear BT.709 RGB (ITU-R BT.2087)
  vec3 rgb709 = vec3(
     1.6605 * rgb2020.r - 0.5876 * rgb2020.g - 0.0728 * rgb2020.b,
    -0.1246 * rgb2020.r + 1.1329 * rgb2020.g - 0.0083 * rgb2020.b,
    -0.0182 * rgb2020.r - 0.1006 * rgb2020.g + 1.1187 * rgb2020.b
  );
  rgb709 = max(rgb709, 0.0);

  // 6) Scale relative to ~203 nit SDR reference white (10000 / 220 ~= 45) & tone-map
  vec3 mapped = toneMapFilmic(rgb709 * 42.0);
  fragColor = vec4(linearToSrgb(mapped), 1.0);
}
`;

function compile(gl, type, src) {
  const s = gl.createShader(type);
  gl.shaderSource(s, src);
  gl.compileShader(s);
  if (!gl.getShaderParameter(s, gl.COMPILE_STATUS)) {
    const msg = gl.getShaderInfoLog(s) || 'shader compile failed';
    gl.deleteShader(s);
    throw new Error(msg);
  }
  return s;
}

export class DvProfile5Shader {
  constructor(video, { colour = null, log = () => {} } = {}) {
    this.video = video;
    this.colour = colour;
    this.log = log;
    this.canvas = null;
    this.gl = null;
    this._program = null;
    this._tex = null;
    this._vbo = null;
    this._alive = false;
    this._rafId = 0;
    this._vfcId = 0;
    this._cueEl = null;
    this._cueListeners = [];
  }

  get active() { return this._alive; }

  static get supported() {
    if (typeof document === 'undefined') return false;
    try {
      const c = document.createElement('canvas');
      return Boolean(c.getContext('webgl2'));
    } catch {
      return false;
    }
  }

  start() {
    if (this._alive) return true;
    const v = this.video;
    if (!v || !DvProfile5Shader.supported) return false;

    const canvas = document.createElement('canvas');
    canvas.className = 'fbz-dvp5-canvas';
    Object.assign(canvas.style, {
      position: 'absolute',
      inset: '0',
      width: '100%',
      height: '100%',
      objectFit: 'contain',
      pointerEvents: 'none',
      zIndex: '1',
    });

    const gl = canvas.getContext('webgl2', {
      alpha: false,
      antialias: false,
      depth: false,
      stencil: false,
      powerPreference: 'high-performance',
      desynchronized: true,
    });
    if (!gl) return false;

    try {
      const vs = compile(gl, gl.VERTEX_SHADER, VERT_SRC);
      const fs = compile(gl, gl.FRAGMENT_SHADER, FRAG_SRC);
      const prog = gl.createProgram();
      gl.attachShader(prog, vs);
      gl.attachShader(prog, fs);
      gl.linkProgram(prog);
      gl.deleteShader(vs);
      gl.deleteShader(fs);
      if (!gl.getProgramParameter(prog, gl.LINK_STATUS)) {
        throw new Error(gl.getProgramInfoLog(prog) || 'program link failed');
      }

      const vbo = gl.createBuffer();
      gl.bindBuffer(gl.ARRAY_BUFFER, vbo);
      gl.bufferData(
        gl.ARRAY_BUFFER,
        new Float32Array([-1, -1, 1, -1, -1, 1, -1, 1, 1, -1, 1, 1]),
        gl.STATIC_DRAW,
      );
      const loc = gl.getAttribLocation(prog, 'aPos');
      gl.enableVertexAttribArray(loc);
      gl.vertexAttribPointer(loc, 2, gl.FLOAT, false, 0, 0);

      const tex = gl.createTexture();
      gl.bindTexture(gl.TEXTURE_2D, tex);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, gl.LINEAR);
      gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MAG_FILTER, gl.LINEAR);

      gl.useProgram(prog);
      gl.uniform1i(gl.getUniformLocation(prog, 'uTex'), 0);
      gl.uniform1i(gl.getUniformLocation(prog, 'uMatrix'), this.colour?.matrix === 9 ? 9 : 1);
      gl.uniform1i(gl.getUniformLocation(prog, 'uFullRange'), this.colour?.fullRange ? 1 : 0);

      this.canvas = canvas;
      this.gl = gl;
      this._program = prog;
      this._tex = tex;
      this._vbo = vbo;
      this._alive = true;
      v.after(canvas);
      this._attachCueOverlay();
      this._schedule();
      this.log('DV Profile 5 WebGL2 色彩校正已启用');
      return true;
    } catch (err) {
      this.log(`DV Profile 5 WebGL2 启动失败: ${err?.message ?? err}`, 'warn');
      this.destroy();
      return false;
    }
  }

  _draw() {
    if (!this._alive || !this.gl || !this.canvas) return;
    const v = this.video;
    if (v.readyState >= 2 && v.videoWidth > 0 && v.videoHeight > 0) {
      const maxW = 1920;
      const scale = v.videoWidth > maxW ? maxW / v.videoWidth : 1;
      const cw = Math.max(2, Math.round(v.videoWidth * scale));
      const ch = Math.max(2, Math.round(v.videoHeight * scale));
      if (this.canvas.width !== cw || this.canvas.height !== ch) {
        this.canvas.width = cw;
        this.canvas.height = ch;
        this.gl.viewport(0, 0, cw, ch);
      }
      try {
        this.gl.activeTexture(this.gl.TEXTURE0);
        this.gl.bindTexture(this.gl.TEXTURE_2D, this._tex);
        this.gl.texImage2D(this.gl.TEXTURE_2D, 0, this.gl.RGBA, this.gl.RGBA, this.gl.UNSIGNED_BYTE, v);
        this.gl.drawArrays(this.gl.TRIANGLES, 0, 6);
      } catch {
        // Cross-origin tainted frame or transient video reset; skip this frame.
      }
    }
    this._schedule();
  }

  _schedule() {
    if (!this._alive) return;
    if (typeof this.video.requestVideoFrameCallback === 'function') {
      this._vfcId = this.video.requestVideoFrameCallback(() => this._draw());
    } else {
      this._rafId = requestAnimationFrame(() => this._draw());
    }
  }

  /** Mirror active native <track> VTT/SRT cues above the WebGL2 canvas (textContent-only, XSS-safe). */
  _attachCueOverlay() {
    const v = this.video;
    if (!v?.textTracks || !this.canvas) return;
    const box = document.createElement('div');
    box.className = 'fbz-dvp5-cues';
    Object.assign(box.style, {
      position: 'absolute',
      left: '6%',
      right: '6%',
      bottom: '9%',
      zIndex: '2',
      display: 'flex',
      flexDirection: 'column',
      alignItems: 'center',
      gap: '4px',
      pointerEvents: 'none',
      textAlign: 'center',
    });
    this.canvas.after(box);
    this._cueEl = box;

    const renderCues = () => {
      if (!this._cueEl || !this._alive) return;
      this._cueEl.textContent = '';
      for (const track of Array.from(v.textTracks)) {
        if (track.mode !== 'showing' || !track.activeCues?.length) continue;
        for (const cue of Array.from(track.activeCues)) {
          const text = typeof cue.text === 'string' ? cue.text.trim() : '';
          if (!text) continue;
          const line = document.createElement('span');
          Object.assign(line.style, {
            padding: '3px 10px',
            borderRadius: '6px',
            background: 'rgba(0, 0, 0, 0.72)',
            color: '#fff',
            fontSize: 'clamp(15px, 2.2vw, 28px)',
            lineHeight: '1.38',
            whiteSpace: 'pre-line',
            textShadow: '0 1px 4px rgba(0,0,0,0.85)',
          });
          line.textContent = text;
          this._cueEl.appendChild(line);
        }
      }
    };

    const bindTrack = (track) => {
      track.addEventListener('cuechange', renderCues);
      this._cueListeners.push(() => track.removeEventListener('cuechange', renderCues));
    };
    for (const t of Array.from(v.textTracks)) bindTrack(t);
    const onAdd = (ev) => { if (ev.track) bindTrack(ev.track); renderCues(); };
    v.textTracks.addEventListener?.('addtrack', onAdd);
    this._cueListeners.push(() => v.textTracks.removeEventListener?.('addtrack', onAdd));
    v.addEventListener('timeupdate', renderCues);
    this._cueListeners.push(() => v.removeEventListener('timeupdate', renderCues));
    renderCues();
  }

  destroy() {
    this._alive = false;
    for (const off of this._cueListeners) { try { off(); } catch {} }
    this._cueListeners = [];
    this._cueEl?.remove();
    this._cueEl = null;
    if (this._vfcId && typeof this.video?.cancelVideoFrameCallback === 'function') {
      try { this.video.cancelVideoFrameCallback(this._vfcId); } catch {}
    }
    if (this._rafId) cancelAnimationFrame(this._rafId);
    this._vfcId = 0;
    this._rafId = 0;
    if (this.gl) {
      try {
        if (this._tex) this.gl.deleteTexture(this._tex);
        if (this._vbo) this.gl.deleteBuffer(this._vbo);
        if (this._program) this.gl.deleteProgram(this._program);
        this.gl.getExtension('WEBGL_lose_context')?.loseContext();
      } catch {}
      this.gl = null;
    }
    this._tex = null;
    this._vbo = null;
    this._program = null;
    this.canvas?.remove();
    this.canvas = null;
  }
}
