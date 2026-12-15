// Announce code block copy status to assistive technologies via a polite live region.

document.addEventListener('DOMContentLoaded', function () {
  const buttons = document.querySelectorAll('.hextra-code-copy-btn');
  if (buttons.length === 0) {
    return;
  }

  let statusRegion = document.querySelector('[data-code-copy-status]');
  if (!statusRegion) {
    statusRegion = document.createElement('div');
    statusRegion.className = 'hx:sr-only';
    statusRegion.setAttribute('role', 'status');
    statusRegion.setAttribute('aria-live', 'polite');
    statusRegion.setAttribute('aria-atomic', 'true');
    statusRegion.setAttribute('data-code-copy-status', '');
    document.body.appendChild(statusRegion);
  }

  let announceFrame = 0;

  const announceCopied = (button) => {
    if (announceFrame) {
      cancelAnimationFrame(announceFrame);
    }
    const message = button.dataset.copiedLabel || 'Copied!';
    statusRegion.textContent = '';
    announceFrame = requestAnimationFrame(function () {
      statusRegion.textContent = message;
      announceFrame = 0;
    });
  };

  buttons.forEach(function (button) {
    const observer = new MutationObserver(function (mutations) {
      for (const mutation of mutations) {
        if (mutation.type !== 'attributes' || mutation.attributeName !== 'class') {
          continue;
        }
        const oldClasses = (mutation.oldValue || '').split(/\s+/);
        if (!oldClasses.includes('copied') && button.classList.contains('copied')) {
          announceCopied(button);
          break;
        }
      }
    });

    observer.observe(button, {
      attributes: true,
      attributeFilter: ['class'],
      attributeOldValue: true,
    });
  });
});
