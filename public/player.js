import { bindVideoFeedback, diagnosticPanel, reportFailure } from './diagnostics.js';
import { videoProxy } from './media-resources.js';

const video = document.getElementById('player');
const hint = document.getElementById('hint');
const source = new URLSearchParams(location.search).get('u');
if (!source) {
  hint.textContent = '缺少视频地址参数 u。';
} else {
  const diagnostics = diagnosticPanel();
  hint.after(diagnostics);
  video.controls = true;
  bindVideoFeedback(video, null, (operation, error) => {
    hint.textContent = '视频播放失败。';
    reportFailure(diagnostics, operation, error);
  });
  video.addEventListener('loadeddata', () => { hint.textContent = '点击播放按钮即可播放。'; });
  video.src = videoProxy(source);
}
